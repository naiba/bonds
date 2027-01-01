import { expect, test, type Page, type Locator } from "@playwright/test";
import { pickCalendarOption, selectBirthdateType } from "./calendar-picker";

test.afterEach(async ({ page }) => {
  expect(await page.pageErrors()).toEqual([]);
});

async function selectJanuaryDay(page: Page, select: Locator, day: number) {
  await expect(select).toHaveText("1");
  await select.click();
  const active = page.locator(
    ".ant-select-dropdown:visible .ant-select-item-option-active",
  );
  await expect(active).toHaveText("1");
  for (let current = 2; current <= day; current++) {
    await page.keyboard.press("ArrowDown");
    await expect(active).toHaveText(String(current));
  }
  await page.keyboard.press("Enter");
  await expect(select).toHaveText(String(day));
  await expect(active).toBeHidden();
}

async function setupEditor(page: Page, installToken = true) {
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
  if (installToken)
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
  async function createContact(
    name: string,
    day: number,
    introducer?: string,
    firstMet?: string,
    year = 2025,
  ) {
    const { id } = await api(contacts, {
      first_name: name,
      first_met_at: firstMet,
      last_name: "Garden",
      first_met_through_contact_id: introducer,
    });
    const path = contacts + "/" + id;
    await api(path + "/dates", {
      year,
      month: 1,
      day,
      remind_me: true,
      label: "Birthdate",
      date_precision: "full",
      calendar_type: "gregorian",
      contact_important_date_type_id: birthdate.id,
    });
    return { id, path, name, day, year };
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
      [String(contact.year), "January", String(contact.day)],
    );
    await expect(yearly).toBeChecked();
  }
  // The exiting spinner can still contribute "loading" to the accessible
  // name after the form has enabled its Save button again.
  const save = modal
    .locator('button[type="submit"]')
    .filter({ hasText: /^Save$/ });
  return {
    api,
    token,
    vault,
    birthdate,
    contacts,
    createContact,
    modal,
    firstName,
    yearly,
    open,
    save,
  };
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

test("snapshot failure leaves the stale editor closed until a fresh read", async ({
  page,
}) => {
  const { createContact, open, modal } = await setupEditor(page);
  const contact = await createContact("Cedar", 1);
  await page.goto(contact.path);
  const endpoint = "**/api" + contact.path + "/edit-snapshot";
  await page.route(
    endpoint,
    (route) =>
      route.fulfill({
        status: 502,
        json: { success: false, error: { message: "Snapshot failed" } },
      }),
    { times: 1 },
  );
  const failed = page.waitForResponse(
    (r) => r.url().endsWith("/edit-snapshot") && r.status() === 502,
  );
  await page
    .getByRole("button", { name: "edit Edit", exact: true })
    .first()
    .click();
  await failed;
  await expect(page.locator(".ant-message-error")).toBeVisible();
  await expect(modal).toBeHidden();
  await open(contact);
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

for (const entry of ["profile", "dates", "reminders"] as const) {
  test(
    "orders writes before dispatch across editor sessions: " + entry,
    async ({ page }, info) => {
      const editor = await setupEditor(page);
      const { api, createContact } = editor;
      const contact = await createContact("Orchid", 1);
      const other = await createContact("Juniper", 11, contact.id);
      const { path } = contact;
      const profile = entry === "profile";
      const reminders = entry === "reminders";
      const endpoint = profile
        ? path
        : path + "/" + entry + "/" + (await api(path + "/" + entry))[0].id;
      const modal = page.locator(".ant-modal:visible");
      const section = page
        .getByRole("navigation", { name: "Contact sections" })
        .getByRole("button", {
          name: reminders ? "Notes and records" : "Profile and contact",
          exact: true,
        });
      const card = page.locator(".ant-card").filter({
        has: page.locator(".ant-card-head-title").filter({
          hasText: reminders ? /^Reminders$/ : /^Important Dates$/,
        }),
      });
      const birthday = modal
        .locator(".ant-form-item")
        .filter({
          has: page.locator("label").filter({ hasText: /^Birthdate$/ }),
        })
        .last();
      const fields = (profile ? birthday : modal).locator(
        ".ant-space-compact .ant-select",
      );
      async function change(day: number, current = 1) {
        if (profile) await editor.open({ ...contact, day: current });
        else await card.locator('[aria-label="edit"]').click();
        await expect(fields).toHaveText(["2025", "January", String(current)]);
        await pickCalendarOption(
          page,
          fields.nth(2),
          new RegExp("^" + day + "$"),
        );
        await modal
          .getByRole("button", { name: profile ? /^Save$/ : /^OK$/i })
          .click();
      }
      await page.goto(other.path);
      await page
        .getByRole("button", { name: "Profile and contact", exact: true })
        .click();
      await page
        .locator('a[href="' + path + '"]')
        .first()
        .click();
      await expect(page).toHaveURL(path);
      await section.click();

      // Hold the request before it reaches the server, not just the response.
      const arrived = Promise.withResolvers<void>();
      const release = Promise.withResolvers<void>();
      const submitted: number[] = [];
      const completed: number[] = [];
      await page.route("**/api" + endpoint, async (route) => {
        if (route.request().method() !== "PUT") return route.continue();
        const body = route.request().postDataJSON();
        const day = profile
          ? body.important_date_changes.update[0].important_date.day
          : body.day;
        submitted.push(day);
        if (day === 2) {
          arrived.resolve();
          await release.promise;
        }
        await route.continue();
      });
      page.on("response", (response) => {
        if (
          response.url().endsWith(endpoint) &&
          response.request().method() === "PUT"
        )
          completed.push(response.status());
      });
      try {
        await change(2);
        await arrived.promise;
        if (profile) {
          await modal
            .getByRole("button", { name: "Cancel", exact: true })
            .click();
        } else {
          await page.goBack();
          await expect(page).toHaveURL(other.path);
          await expect(modal).toBeHidden();
          // Unrelated contacts must still be editable while this one waits.
          await editor.open(other);
          await editor.firstName.fill("Jasmine");
          await editor.save.click();
          await expect(editor.modal).toBeHidden();
          expect((await api(other.path)).first_name).toBe("Jasmine");
          await page.goForward();
          await expect(page).toHaveURL(path);
          await expect(
            page.getByText("Orchid Garden", { exact: true }).first(),
          ).toBeVisible();
          await section.click();
        }
        await expect(modal).toBeHidden();
        await change(3);
        await expect(modal.locator(".ant-btn-loading")).toBeVisible();
        expect(submitted).toEqual([2]);
      } finally {
        release.resolve();
      }
      await expect.poll(() => completed).toEqual([200, 200]);
      expect(submitted).toEqual([2, 3]);
      await expect(modal).toBeHidden();
      await page.reload();
      await section.click();
      await expect(card.locator('[aria-label="edit"]')).toBeVisible();
      expect(await api(path + "/dates")).toMatchObject([
        { day: reminders ? 1 : 3, remind_me: true },
      ]);
      expect(await api(path + "/reminders")).toMatchObject([{ day: 3 }]);
      expect(await api(other.path + "/reminders")).toMatchObject([{ day: 11 }]);
      await page.screenshot({
        path: info.outputPath("reloaded-" + entry + ".png"),
        animations: "disabled",
        fullPage: true,
      });
      // Returning to an older value is a new intent, not a replay.
      await change(2, 3);
      await expect.poll(() => completed).toEqual([200, 200, 200]);
      await expect(modal).toBeHidden();
      expect(await api(path + "/dates")).toMatchObject([
        { day: reminders ? 1 : 2 },
      ]);
      expect(await api(path + "/reminders")).toMatchObject([{ day: 2 }]);
      console.log(entry, "intentional change back", submitted, completed);
    },
  );
}

test("list, profile and demographics follow the viewer's birthday boundary", async ({
  page,
}, info) => {
  const { contacts, api, token, vault, birthdate } = await setupEditor(page);
  // These two viewer days are always distinct, even with the same browser clock.
  const east = "Pacific/Kiritimati";
  const west = "Pacific/Pago_Pago";
  const now = new Date();
  const [month, day, year] = new Intl.DateTimeFormat("en-US", {
    timeZone: east,
  })
    .format(now)
    .split("/")
    .map(Number);
  const age = month === 2 && day === 29 ? 24 : 25;
  const birthday = { year: year - age, month, day };
  const { id } = await api(contacts, {
    first_name: "Orchid",
    last_name: "Garden",
  });
  const path = contacts + "/" + id;
  expect(
    await api(path + "/dates", {
      ...birthday,
      label: "Birthdate",
      calendar_type: "gregorian",
      date_precision: "full",
      contact_important_date_type_id: birthdate.id,
    }),
  ).toMatchObject(birthday);
  for (const [timezone, expected] of [
    [west, age - 1],
    [east, age],
  ] as const) {
    const preferences = await page.request.put("/api/settings/preferences", {
      headers: { Authorization: "Bearer " + token },
      data: { timezone, contact_list_columns: ["name", "birthday", "age"] },
    });
    expect(preferences.status()).toBe(200);
    expect((await preferences.json()).data.timezone).toBe(timezone);
    await page.goto(contacts);
    const row = page.locator("tr").filter({ hasText: "Orchid" });
    await expect(
      row.getByRole("cell", { name: String(expected), exact: true }),
    ).toBeVisible();
    expect((await api(path)).age).toBe(expected);
    expect(
      (await api(contacts)).find((c: { id: string }) => c.id === id).age,
    ).toBe(expected);
    const report = await api(vault + "/reports/demographics");
    expect(
      report.dimensions.find((d: { key: string }) => d.key === "age"),
    ).toMatchObject({
      known: 1,
      unset: 0,
      buckets: [{ value: expected === 25 ? "25_34" : "18_24", count: 1 }],
    });
    await page.goto(path);
    await page
      .getByRole("button", { name: "Profile and contact", exact: true })
      .click();
    const dates = page
      .locator(".ant-card")
      .filter({ hasText: "Important Dates" });
    await expect(page.getByTestId("contact-summary-card")).toContainText(
      expected + " years old",
    );
    await expect(dates).toContainText(expected + " years old");
    await page.screenshot({
      path: info.outputPath("age-" + expected + ".png"),
      fullPage: true,
      animations: "disabled",
    });
  }
});

for (const scenario of [
  "create",
  "delete",
  "delete after loading",
  "revert",
  "edit pending",
  "edit during success",
  "success",
]) {
  test("profile date after label save: " + scenario, async ({ page }, info) => {
    const afterLoading = scenario === "delete after loading";
    const change = afterLoading ? "delete" : scenario;
    const { api, vault, createContact, modal, open, save, firstName } =
      await setupEditor(page);
    const label = await api(vault + "/settings/labels", { name: "Gardeners" });
    const extraLabel =
      change === "create"
        ? await api(vault + "/settings/labels", { name: "Neighbors" })
        : undefined;
    const contact = await createContact("Iris", 1);
    const { path } = contact;
    const [birthday] = await api(path + "/dates");
    const [reminder] = await api(path + "/reminders");
    await page.clock.setFixedTime(new Date("2025-01-03T12:00:00Z"));
    await page.goto(path);
    await open(contact);
    const labels = modal
      .locator(".ant-select")
      .filter({ has: page.locator("#label_ids") });
    const dropdown = page.locator(".ant-select-dropdown:visible");
    const selectedLabels = extraLabel
      ? ["Gardeners", "Neighbors"]
      : ["Gardeners"];
    await expect(modal).toHaveCSS("transform", "none");
    await labels.click();
    // A mounted option can still move as the popup opens. Confirm the
    // selection before editing dates or waiting for the injected POST failure.
    await expect(dropdown).toHaveCSS("transform", "none");
    await expect(dropdown).toHaveCSS("opacity", "1");
    for (const name of selectedLabels) {
      await dropdown
        .locator(".ant-select-item-option")
        .filter({ hasText: name })
        .click();
      await expect(labels).toContainText(name);
    }
    await firstName.click();

    const day = modal
      .locator(".ant-form-item")
      .filter({ has: page.locator("label").filter({ hasText: /^Birthdate$/ }) })
      .last()
      .locator(".ant-space-compact .ant-select")
      .nth(2);
    const panel = modal
      .locator(".ant-collapse")
      .filter({ hasText: "Other important dates" });
    const fields = panel.locator(".ant-space-compact .ant-select");
    const inFlight = change.startsWith("edit ");
    const failLabel = !change.endsWith("success");
    const adding = change !== "delete" && change !== "revert";
    if (adding) {
      await modal.getByText(/Other important dates/).click();
      await panel.locator(".ant-btn-dashed").click();
      await panel.locator("input.ant-input").fill("Garden Day");
      await pickCalendarOption(page, fields.nth(1), /^April$/);
      await pickCalendarOption(page, fields.nth(2), /^9$/);
      await panel.getByRole("switch").click();
      await expect(panel.getByRole("switch")).toBeChecked();
    } else if (change === "delete") {
      await modal
        .getByRole("button", { name: "Delete", exact: true })
        .first()
        .click();
    } else {
      await pickCalendarOption(page, day, /^2$/);
    }

    // The profile commits independently. A later label failure leaves this
    // same form open, including edits made while the PUT response was pending.
    let attempts = 0;
    let extraAttempts = 0;
    await page.route("**/api" + path + "/labels", async (route) => {
      if (route.request().method() !== "POST") return route.continue();
      if (route.request().postDataJSON().label_id !== label.id) {
        extraAttempts++;
        return route.continue();
      }
      if (++attempts === 1 && failLabel) {
        if (afterLoading) {
          await expect(save).toHaveClass(/ant-btn-loading( |$)/);
          await expect(save.locator(".ant-btn-loading-icon")).toHaveCSS(
            "opacity",
            "1",
          );
        }
        return route.fulfill({
          status: 503,
          json: { success: false, error: { message: "Label unavailable" } },
        });
      }
      return route.continue();
    });
    const held = Promise.withResolvers<void>();
    const release = Promise.withResolvers<void>();
    if (inFlight) {
      await page.route("**/api" + path, async (route) => {
        if (route.request().method() !== "PUT") return route.continue();
        const response = await route.fetch();
        held.resolve();
        await release.promise;
        await route.fulfill({ response });
      });
    }
    const labelStatuses: number[] = [];
    const profileStatuses: number[] = [];
    page.on("response", (response) => {
      if (
        response.url().endsWith(path + "/labels") &&
        response.request().method() === "POST" &&
        response.request().postDataJSON().label_id === label.id
      )
        labelStatuses.push(response.status());
      if (
        response.url().endsWith(path) &&
        response.request().method() === "PUT"
      ) {
        profileStatuses.push(response.status());
      }
    });
    for (const name of selectedLabels) {
      await expect(labels).toContainText(name);
    }
    try {
      await save.click();
      if (inFlight) {
        await held.promise;
        await pickCalendarOption(page, fields.nth(2), /^10$/);
      }
    } finally {
      release.resolve();
    }
    await expect.poll(() => profileStatuses).toEqual([200]);
    await expect.poll(() => attempts).toBe(1);
    if (failLabel) await expect.poll(() => labelStatuses).toEqual([503]);
    const committed = await api(path + "/dates");
    const linked = await api(path + "/reminders");
    expect(committed).toHaveLength(adding ? 2 : change === "delete" ? 0 : 1);
    expect(linked).toHaveLength(committed.length);
    const garden = committed.find(
      (d: { label: string }) => d.label === "Garden Day",
    );
    const gardenReminder = linked.find(
      (r: { label: string }) => r.label === "Garden Day",
    );
    if (adding) {
      expect(garden).toMatchObject({ day: 9, month: 4, remind_me: true });
      expect(gardenReminder).toMatchObject({ day: 9, month: 4 });
    }
    if (change !== "success") {
      await expect(modal).toBeVisible();
      await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
      if (failLabel) {
        expect(await api(path + "/labels")).toMatchObject(
          extraLabel ? [{ label_id: extraLabel.id }] : [],
        );
      } else {
        const completion = page.getByText("Contact updated", { exact: true });
        await expect(completion).toBeVisible();
        await expect(save).toBeEnabled();
        expect(await api(path + "/labels")).toMatchObject([
          { label_id: label.id },
        ]);
      }
      if (inFlight) await expect(fields.nth(2)).toHaveText("10");
      if (change === "revert") {
        expect(committed).toMatchObject([{ id: birthday.id, day: 2 }]);
        await pickCalendarOption(page, day, /^1$/);
      }
      await expect(modal.locator('button[type="submit"]')).toHaveCount(1);
      await expect(save).toBeVisible();
      await expect(save).toHaveText("Save");
      await expect(save).toBeEnabled();
      await expect(save).not.toHaveClass(/ant-btn-loading( |$)/);
      if (afterLoading)
        await expect(save.locator(".ant-btn-loading-icon")).toHaveCount(0);
      await save.click();
    }
    await expect(modal).toBeHidden();
    expect(profileStatuses).toEqual(
      inFlight || change === "revert" ? [200, 200] : [200],
    );
    expect(attempts).toBe(failLabel ? 2 : 1);
    expect(extraAttempts).toBe(extraLabel ? 1 : 0);
    const assigned = await api(path + "/labels");
    expect(assigned).toHaveLength(extraLabel ? 2 : 1);
    for (const expectedLabel of extraLabel ? [label, extraLabel] : [label]) {
      expect(assigned).toContainEqual(
        expect.objectContaining({ label_id: expectedLabel.id }),
      );
    }

    const expected =
      change === "delete"
        ? []
        : [
            {
              id: birthday.id,
              reminder: reminder.id,
              month: 1,
              day: 1,
              display: "Jan 1, 2025",
            },
          ];
    if (adding) {
      const day = inFlight ? 10 : 9;
      expected.push({
        id: garden.id,
        reminder: gardenReminder.id,
        month: 4,
        day,
        display: "Apr " + day + ", 2025",
      });
    }
    const dates = await api(path + "/dates");
    const reminders = await api(path + "/reminders");
    const pending = await api(vault + "/reminders");
    for (const rows of [dates, reminders, pending])
      expect(rows).toHaveLength(expected.length);
    await page.reload();
    await page.getByRole("button", { name: "Profile and contact" }).click();
    const card = page
      .locator(".ant-card")
      .filter({ hasText: "Important Dates" });
    await expect(card).toBeVisible();
    await expect(card.locator('[aria-label="edit"]')).toHaveCount(
      expected.length,
    );
    for (const { id, reminder, month, day, display } of expected) {
      expect(dates).toContainEqual(
        expect.objectContaining({ id, month, day, remind_me: true }),
      );
      expect(reminders).toContainEqual(
        expect.objectContaining({ id: reminder, month, day }),
      );
      expect(pending).toContainEqual(
        expect.objectContaining({
          id: reminder,
          next_occurrence: expect.stringMatching(
            new RegExp("-0" + month + "-" + String(day).padStart(2, "0") + "$"),
          ),
        }),
      );
      await expect(card.getByText(display, { exact: true })).toBeVisible();
    }
    await card.screenshot({
      path: info.outputPath("profile-dates.png"),
      animations: "disabled",
    });
  });
}

// Nuuk skips 23:00 on March 27. That hour still exists in Cape Verde.
for (const timezoneId of ["America/Nuuk", "UTC"]) {
  test.describe(timezoneId, () => {
    test.use({ timezoneId });
    test("viewer birthday and call times across a browser clock gap", async ({
      page,
    }, info) => {
      const { contacts, birthdate, token, api } = await setupEditor(page);
      const timezone = "Atlantic/Cape_Verde";
      const pref = await page.request.put("/api/settings/preferences", {
        headers: { Authorization: "Bearer " + token },
        data: { timezone, date_format: "YYYY-MM-DD" },
      });
      expect(pref.status()).toBe(200);
      expect((await api("/settings/preferences")).timezone).toBe(timezone);
      const path =
        contacts +
        "/" +
        (await api(contacts, { first_name: "Violet", last_name: "Garden" })).id;
      const birthday = { year: 2002, month: 3, day: 28 };
      expect(
        await api(path + "/dates", {
          ...birthday,
          label: "Birthdate",
          calendar_type: "gregorian",
          date_precision: "full",
          contact_important_date_type_id: birthdate.id,
          remind_me: true,
        }),
      ).toMatchObject(birthday);
      const times = [
        ["2027-03-27T23:30:00Z", "2027-03-27 22:30", 24],
        ["2027-03-28T00:30:00Z", "2027-03-27 23:30", 24],
        ["2027-03-28T01:30:00Z", "2027-03-28 00:30", 25],
      ] as const;
      for (const [instant, wall, age] of times) {
        const call = await api(path + "/calls", {
          called_at: instant,
          type: "phone",
          who_initiated: "me",
          duration: 60,
        });
        expect(Date.parse(call.called_at)).toEqual(Date.parse(instant));
        await page.clock.setFixedTime(new Date(instant));
        await page.goto(path);
        await page
          .getByRole("button", { name: "Profile and contact", exact: true })
          .click();
        const summary = page.getByTestId("contact-summary-card");
        const dates = page
          .locator(".ant-card")
          .filter({ hasText: "Important Dates" });
        await expect(dates).toContainText("2002-03-28");
        for (const section of [summary, dates]) {
          await expect(section).toContainText("years old");
          expect
            .soft(await section.innerText(), wall)
            .toContain(age + " years old");
        }
        await dates.screenshot({
          path: info.outputPath("birthday-" + instant.slice(11, 13) + ".png"),
          animations: "disabled",
        });
      }
      await page
        .getByRole("button", { name: "Notes and records", exact: true })
        .click();
      const calls = page
        .locator(".ant-card")
        .filter({
          has: page.locator(".ant-card-head-title", { hasText: "Calls" }),
        })
        .locator(".ant-list-item");
      await expect(calls).toHaveCount(times.length);
      for (const [, wall] of times)
        expect
          .soft(
            (await calls.allInnerTexts()).filter((text) => text.includes(wall)),
            wall,
          )
          .toHaveLength(1);
      await calls.first().screenshot({
        path: info.outputPath("call.png"),
        animations: "disabled",
      });
    });
  });
}

for (const outcome of [
  "undelivered",
  "lost",
  "rescheduled",
  "removed",
  "late",
] as const) {
  test(
    "recover a profile save after a gateway failure: " + outcome,
    async ({ page }) => {
      const { api, vault, createContact, modal, open, save } =
        await setupEditor(page);
      const contact = await createContact("Cedar", 1);
      const { path } = contact;
      await page.clock.setFixedTime(new Date("2025-01-03T12:00:00Z"));
      await page.goto(path);
      await open(contact);
      await expect(modal).toHaveCSS("transform", "none");
      const panel = modal
        .locator(".ant-collapse")
        .filter({ hasText: "Other important dates" });
      const fields = panel.locator(".ant-space-compact .ant-select");
      await modal.getByText(/Other important dates/).click();
      await panel.locator(".ant-btn-dashed").click();
      await panel.locator("input.ant-input").fill("Festival");
      await pickCalendarOption(page, fields.nth(1), /^April$/);
      await pickCalendarOption(page, fields.nth(2), /^9$/);
      await panel.getByRole("switch").click();
      await expect(panel.getByRole("switch")).toBeChecked();

      const delivered = outcome !== "undelivered" && outcome !== "late";
      const endpoint = "**/api" + path;
      let original: object | undefined;
      await page.route(endpoint, async (route) => {
        if (route.request().method() !== "PUT" || original)
          return route.continue();
        original = route.request().postDataJSON();
        if (delivered) expect((await route.fetch()).status()).toBe(200);
        await route.fulfill({
          status: 502,
          json: { success: false, error: { message: "Upstream unavailable" } },
        });
      });
      const failed = page.waitForResponse(
        (r) => r.url().endsWith(path) && r.status() === 502,
      );
      await save.click();
      await failed;
      await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
      const rows = async (url: string) =>
        (await api(url)).filter(
          (row: { label: string }) => row.label === "Festival",
        );
      const first = await rows(path + "/dates");
      const linked = await rows(path + "/reminders");
      expect(first).toHaveLength(delivered ? 1 : 0);
      expect(linked).toHaveLength(first.length);
      const changed = outcome === "rescheduled" || outcome === "late";
      if (changed) await pickCalendarOption(page, fields.nth(2), /^10$/);
      if (outcome === "removed")
        await panel
          .getByRole("button", { name: "Delete", exact: true })
          .click();
      await save.click();
      await expect(modal).toBeHidden();
      if (outcome === "late") {
        const token = await page.evaluate(() => localStorage.getItem("token"));
        const late = await page.request.put("/api" + path, {
          headers: { Authorization: "Bearer " + token },
          data: original,
        });
        expect(late.status()).toBe(409);
      }
      await page.reload();
      const expected =
        outcome === "removed" ? [] : [{ day: changed ? 10 : 9, month: 4 }];
      const dates = await rows(path + "/dates");
      const reminders = await rows(path + "/reminders");
      expect(dates).toMatchObject(expected);
      expect(reminders).toMatchObject(expected);
      const pending = await rows(vault + "/reminders");
      expect(pending).toMatchObject(expected);
      if (dates.length) {
        expect(pending[0].id).toBe(reminders[0].id);
        expect(pending[0].next_occurrence).toMatch(
          changed ? /-04-10$/ : /-04-09$/,
        );
      }
      if (delivered && dates.length) {
        expect(dates[0].id).toBe(first[0].id);
        expect(reminders[0].id).toBe(linked[0].id);
      }
    },
  );
}

test("recover two equal profile rows after lost receipt and partial label failure", async ({
  page,
}) => {
  const { api, vault, createContact, modal, open, save, firstName } =
    await setupEditor(page);
  const label = await api(vault + "/settings/labels", { name: "Meadow" });
  const other = await api(vault + "/settings/labels", { name: "Forest" });
  const contact = await createContact("Willow", 1);
  const { path } = contact;
  await page.clock.setFixedTime(new Date("2025-01-03T12:00:00Z"));
  await page.goto(path);
  await open(contact);
  await expect(modal).toHaveCSS("transform", "none");
  const labels = modal
    .locator(".ant-select")
    .filter({ has: page.locator("#label_ids") });
  await labels.click();
  const menu = page.locator(".ant-select-dropdown:visible");
  await expect(menu).toHaveCSS("transform", "none");
  for (const name of ["Meadow", "Forest"]) {
    await menu
      .locator(".ant-select-item-option")
      .filter({ hasText: name })
      .click();
    await expect(labels).toContainText(name);
  }
  await firstName.click();
  const panel = modal
    .locator(".ant-collapse")
    .filter({ hasText: "Other important dates" });
  await modal.getByText(/Other important dates/).click();
  const fields = panel.locator(".ant-space-compact .ant-select");
  for (const i of [0, 1]) {
    await panel.locator(".ant-btn-dashed").click();
    await panel.locator("input.ant-input").nth(i).fill("Festival");
    await pickCalendarOption(page, fields.nth(3 * i + 1), /^April$/);
    await pickCalendarOption(page, fields.nth(3 * i + 2), /^9$/);
    await panel.getByRole("switch").nth(i).click();
    await expect(panel.getByRole("switch").nth(i)).toBeChecked();
  }
  const held = Promise.withResolvers<number[]>();
  const release = Promise.withResolvers<void>();
  let writes = 0;
  await page.route("**/api" + path, async (route) => {
    if (route.request().method() !== "PUT" || ++writes !== 1)
      return route.continue();
    const response = await route.fetch();
    held.resolve((await response.json()).data.created_important_date_ids);
    await release.promise;
    await route.fulfill({
      status: 502,
      json: { success: false, error: { message: "Upstream unavailable" } },
    });
  });
  const attempts: number[] = [];
  await page.route("**/api" + path + "/labels", async (route) => {
    if (route.request().method() !== "POST") return route.continue();
    const id = route.request().postDataJSON().label_id;
    const fail = id === label.id && !attempts.includes(id);
    attempts.push(id);
    if (fail)
      return route.fulfill({
        status: 503,
        json: { success: false, error: { message: "Label unavailable" } },
      });
    return route.continue();
  });
  await save.click();
  const ids = await held.promise;
  try {
    expect(ids).toHaveLength(2);
    expect(ids[0]).not.toBe(ids[1]);
    await panel
      .getByRole("button", { name: "Delete", exact: true })
      .first()
      .click();
    await expect(fields).toHaveCount(3);
    await pickCalendarOption(page, fields.nth(2), /^10$/);
  } finally {
    release.resolve();
  }
  await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
  await save.click();
  await expect.poll(() => attempts.length).toBe(2);
  await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
  expect(await api(path + "/labels")).toMatchObject([{ label_id: other.id }]);
  await save.click();
  await expect(modal).toBeHidden();
  expect(writes).toBe(2);
  expect(attempts.filter((id) => id === other.id)).toHaveLength(1);
  expect(await api(path + "/labels")).toHaveLength(2);
  await page.reload();
  const festival = (row: { label: string }) => row.label === "Festival";
  expect((await api(path + "/dates")).filter(festival)).toMatchObject([
    { id: ids[1], day: 10, month: 4 },
  ]);
  expect((await api(path + "/reminders")).filter(festival)).toMatchObject([
    { day: 10, month: 4 },
  ]);
  expect((await api(vault + "/reminders")).filter(festival)).toMatchObject([
    { next_occurrence: expect.stringMatching(/-04-10$/) },
  ]);
});

async function failOnce(
  page: Page,
  path: string,
  method: string,
  delivered: boolean,
) {
  let attempt = 0;
  await page.route("**/api" + path, async (route) => {
    if (route.request().method() !== method) return route.continue();
    const body = route.request().postDataJSON();
    console.log(
      "request",
      ++attempt,
      method,
      path.split("/").at(-1),
      body.first_name,
      body.first_met_at,
      body.label,
      body.month,
      body.day,
    );
    if (attempt !== 1) return route.continue();
    if (delivered) {
      const response = await route.fetch();
      console.log("upstream", response.status());
      expect(response.status()).toBe(method === "POST" ? 201 : 200);
    }
    await route.fulfill({
      status: 502,
      json: { success: false, error: { message: "Upstream unavailable" } },
    });
  });
  return page.waitForResponse(
    (r) => r.url().endsWith(path) && r.status() === 502,
  );
}
for (const delivered of [true, false]) {
  test(
    "renew profile after lost acknowledgement delivered=" + delivered,
    async ({ page }, info) => {
      const { api, createContact, open, modal, save, firstName } =
        await setupEditor(page);
      const contact = await createContact(
          "Maple",
          1,
          undefined,
          "2025-01-01T00:00:00Z",
        ),
        path = contact.path;
      await page.goto(path);
      await open(contact);
      const fields = (label: RegExp) =>
        modal
          .locator(".ant-form-item")
          .filter({ has: page.locator("label").filter({ hasText: label }) })
          .last()
          .locator(".ant-space-compact .ant-select");
      const met = fields(/^First met$/);
      await expect(met).toHaveText(["2025", "January", "1"]);
      await selectJanuaryDay(page, met.nth(2), 2);
      await firstName.fill("Blossom");
      const failure = failOnce(page, path, "PUT", delivered);
      await save.click();
      await failure;
      await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
      const before = await api(path);
      console.log("committed", before.first_name, before.first_met_at);
      expect(before.first_name).toBe(delivered ? "Blossom" : "Maple");
      expect(before.first_met_at).toContain(
        delivered ? "2025-01-02" : "2025-01-01",
      );
      await modal.getByRole("button", { name: /cancel/i }).click();
      await expect(modal).toBeHidden();
      await page
        .getByRole("button", { name: "edit Edit", exact: true })
        .first()
        .click();
      await expect(met).toHaveCount(3);
      await expect(firstName).toHaveValue(before.first_name);
      await expect(met).toHaveText(["2025", "January", delivered ? "2" : "1"]);
      console.log(
        "reopened",
        await firstName.inputValue(),
        await met.allTextContents(),
      );
      await page.screenshot({ path: info.outputPath("reopened.png") });
      await selectJanuaryDay(page, fields(/^Birthdate$/).nth(2), 3);
      await save.click();
      await expect(modal).toBeHidden();
      const after = await api(path),
        dates = await api(path + "/dates"),
        reminders = await api(path + "/reminders");
      console.log(
        "resaved",
        after.first_name,
        after.first_met_at,
        dates.map(
          (d: {
            id: number;
            month: number;
            day: number;
            next_occurrence: string;
          }) => [d.id, d.day],
        ),
        reminders.map(
          (d: {
            id: number;
            month: number;
            day: number;
            next_occurrence: string;
          }) => [d.id, d.day],
        ),
      );
      expect(dates).toMatchObject([{ day: 3 }]);
      expect(reminders).toMatchObject([{ day: 3 }]);
      expect([after.first_name, after.first_met_at]).toEqual([
        before.first_name,
        before.first_met_at,
      ]);
    },
  );
  for (const item of ["dates", "reminders"])
    for (const change of [false, true]) {
      test(
        "same " + item + " draft delivered=" + delivered + " changed=" + change,
        async ({ page }, info) => {
          const { api, createContact, vault, token } = await setupEditor(page);
          const { path } = await createContact("Cedar", 1);
          const date = item === "dates",
            label =
              (date ? "Garden" : "Walk") +
              (delivered ? "Lost" : "Unsent") +
              (change ? "Edit" : "Repeat");
          await page.goto(path);
          await page
            .getByRole("navigation", { name: "Contact sections" })
            .getByRole("button", {
              name: date ? "Profile and contact" : "Notes and records",
              exact: true,
            })
            .click();
          const card = page
            .locator(".ant-card")
            .filter({ hasText: date ? "Important Dates" : /^Reminders/ });

          await card.getByRole("button", { name: /add/i }).click();
          const dialog = page.locator(".ant-modal:visible");
          await expect(dialog).toHaveCSS("transform", "none");
          await dialog.locator("input.ant-input").first().fill(label);
          const fields = dialog.locator(".ant-space-compact .ant-select");
          if (date) {
            await dialog.getByRole("switch").click();
            await expect(dialog.getByRole("switch")).toBeChecked();
          } else {
            await dialog
              .locator(".ant-form-item")
              .filter({ hasText: /frequency/i })
              .locator(".ant-select")
              .click();
            await page
              .locator(".ant-select-dropdown:visible .ant-select-item-option")
              .filter({ hasText: /yearly/i })
              .click();
            await dialog.locator(".ant-modal-header").click();
          }
          await dialog.getByText("Month & day", { exact: true }).click();
          await expect(fields).toHaveCount(2);
          await pickCalendarOption(page, fields.nth(0), /^April$/);
          await pickCalendarOption(page, fields.nth(1), /^9$/);
          await expect(fields).toHaveText(["April", "9"]);
          const submit = dialog.locator(".ant-modal-footer .ant-btn-primary");
          const failed = failOnce(page, path + "/" + item, "POST", delivered);
          await submit.click();
          await page.mouse.move(0, 0);
          const failedResponse = await failed;
          await expect(dialog.locator(".ant-btn-loading")).toHaveCount(0);
          const rows = async (url: string) =>
            (await api(url))
              .filter((d: { label: string }) => d.label === label)
              .map(
                (d: {
                  id: number;
                  month: number;
                  day: number;
                  next_occurrence: string;
                }) => [d.id, d.month, d.day, d.next_occurrence],
              );
          const original = await rows(path + "/" + item);
          console.log(label, "committed", JSON.stringify(original));
          expect(original).toHaveLength(delivered ? 1 : 0);
          if (change) await pickCalendarOption(page, fields.nth(1), /^10$/);
          if (!delivered && change) {
            const resolve = path + "/profile-submissions";
            await page.route(
              "**/api" + resolve,
              async (route) => {
                const response = await route.fetch();
                expect(response.status()).toBe(200);
                expect(
                  (await response.json()).data.previous_committed,
                ).toBeFalsy();
                await route.fulfill({ status: 502, json: { success: false } });
              },
              { times: 1 },
            );
            const lost = page.waitForResponse(
              (r) => r.url().endsWith(resolve) && r.status() === 502,
            );
            await submit.click();
            await lost;
            await expect(dialog.locator(".ant-btn-loading")).toHaveCount(0);
          }
          await submit.click();
          await expect(dialog).toBeHidden();
          await page.reload();
          await expect(
            card
              .or(page.getByRole("navigation", { name: "Contact sections" }))
              .first(),
          ).toBeVisible();
          await page.screenshot({ path: info.outputPath("reloaded.png") });
          if (!delivered && change) {
            const late = await page.request.post("/api" + path + "/" + item, {
              headers: { Authorization: "Bearer " + token },
              data: failedResponse.request().postDataJSON(),
            });
            expect(late.status()).toBe(409);
            console.log(label, "sealed late create", late.status());
          }
          const final = await rows(path + "/" + item),
            linked = await rows(path + "/reminders"),
            pending = await rows(vault + "/reminders");
          console.log(
            label,
            "final",
            JSON.stringify({ final, linked, pending }),
          );
          expect(final.map((r: number[]) => r[2])).toEqual([change ? 10 : 9]);
          expect(linked).toHaveLength(1);
          expect(pending).toHaveLength(1);
          if (delivered) expect(final[0][0]).toEqual(original[0][0]);
        },
      );
    }
}

// The fading spinner may still add "loading" to the accessible name
// after the submit button is enabled. Scope the visible caption to this form.
async function submitCalendarEdit(dialog: Locator, profile = false) {
  const submit = dialog
    .getByRole("button")
    .filter({ hasText: profile ? /^Save$/ : /^OK$/i });
  await expect(submit).toHaveCount(1);
  await expect(submit).toBeVisible();
  await expect(submit).toBeEnabled();
  await expect(submit).not.toHaveClass(/ant-btn-loading/);
  await submit.click();
}

// These January birthdays recur yearly. Newly registered users receive
// notifications at 09:00 UTC on the server, independently of page.clock.
function nextJanuaryReminder(day: number, now = new Date()) {
  const due = new Date(Date.UTC(now.getUTCFullYear(), 0, day, 9));
  if (due < now) due.setUTCFullYear(due.getUTCFullYear() + 1);
  return due.toISOString().slice(0, 10);
}

test("January reminder rolls over only after the UTC notification time", () => {
  for (const [instant, day, expected] of [
    ["2026-12-31T23:59:59Z", 1, "2027-01-01"],
    ["2027-01-01T08:59:59Z", 1, "2027-01-01"],
    ["2027-01-01T09:00:00Z", 1, "2027-01-01"],
    ["2027-01-01T09:00:00.001Z", 1, "2028-01-01"],
    ["2027-01-01T14:30:00Z", 2, "2027-01-02"],
    ["2028-01-03T14:30:00Z", 3, "2029-01-03"],
  ] as const) {
    expect(nextJanuaryReminder(day, new Date(instant))).toBe(expected);
  }
});

function januaryEditorState(reminderOnly: boolean, day: number) {
  return [reminderOnly ? 1 : day, day, nextJanuaryReminder(day), 1, 1];
}

async function waitForCalendarSpinner(dialog: Locator) {
  await expect(
    dialog.locator(".ant-btn-loading .ant-btn-loading-icon"),
  ).toHaveCSS("opacity", "1");
}

for (const entry of ["profile", "dates", "reminders"]) {
  for (const timing of ["immediate", "after loading"])
    test(
      "delayed " + entry + " request cannot revert a later session " + timing,
      async ({ page }, info) => {
        const editor = await setupEditor(page);
        const { api, createContact, token, vault } = editor;
        const contact = await createContact("Orchid", 1);
        const path = contact.path;
        const profile = entry === "profile",
          rem = entry === "reminders";
        const endpoint = profile
          ? path
          : path + "/" + entry + "/" + (await api(path + "/" + entry))[0].id;
        let original: object | undefined;
        await page.route("**/api" + endpoint, async (route) => {
          if (route.request().method() !== "PUT" || original)
            return route.continue();
          original = route.request().postDataJSON();
          if (timing === "after loading") await waitForCalendarSpinner(modal);
          await route.fulfill({
            status: 502,
            json: { success: false, error: { message: "Gateway lost" } },
          });
        });
        await page.goto(path);
        const modal = page.locator(".ant-modal:visible");
        const card = page.locator(".ant-card").filter({
          has: page
            .locator(".ant-card-head-title")
            .filter({ hasText: rem ? /^Reminders$/ : /^Important Dates$/ }),
        });
        if (!profile)
          await page
            .getByRole("navigation", { name: "Contact sections" })
            .getByRole("button", {
              name: rem ? "Notes and records" : "Profile and contact",
              exact: true,
            })
            .click();
        const picker = (
          profile
            ? modal
                .locator(".ant-form-item")
                .filter({
                  has: page.locator("label").filter({ hasText: /^Birthdate$/ }),
                })
                .last()
            : modal
        ).locator(".ant-space-compact .ant-select");
        async function change(day: number) {
          if (profile) await editor.open(contact);
          else await card.locator('[aria-label="edit"]').click();
          await expect(modal).toHaveCSS("transform", "none");
          await expect(picker).toHaveText(["2025", "January", "1"]);
          await pickCalendarOption(
            page,
            picker.nth(2),
            new RegExp("^" + day + "$"),
          );
          const response = page.waitForResponse(
            (r) => r.url().endsWith(endpoint) && r.request().method() === "PUT",
          );
          await submitCalendarEdit(modal, profile);
          await page.mouse.move(0, 0);
          return (await response).status();
        }
        expect(await change(2)).toBe(502);
        await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
        await modal.getByRole("button", { name: /cancel/i }).click();
        await expect(modal).toBeHidden();
        expect(await change(3)).toBe(200);
        await expect(modal).toBeHidden();
        async function read() {
          const result = [];
          for (const p of [
            path + "/dates",
            path + "/reminders",
            vault + "/reminders",
          ]) {
            const rows = await api(p);
            // The year can roll over between reads without changing the edit.
            if (p === vault + "/reminders")
              expect(rows).toMatchObject([
                { next_occurrence: nextJanuaryReminder(3) },
              ]);
            result.push(
              rows.map((d: { id: number; month: number; day: number }) => [
                d.id,
                d.day,
                d.month,
              ]),
            );
          }
          return result;
        }
        const before = await read();
        console.log("new session", entry, JSON.stringify(before));
        expect(before[1][0][1]).toBe(3);
        expect(before[2][0][1]).toBe(3);
        expect(original).toBeDefined();
        const late = await page.request.put("/api" + endpoint, {
          headers: { Authorization: "Bearer " + token },
          data: original,
        });
        const after = await read();
        console.log(
          "after delayed",
          entry,
          "status",
          late.status(),
          JSON.stringify(after),
        );
        await page.reload();
        await expect(
          page.getByRole("navigation", { name: "Contact sections" }),
        ).toBeVisible();
        await page.screenshot({
          path: info.outputPath("after-delayed-request.png"),
        });
        expect(after).toEqual(before);
        expect(await read()).toEqual(before);
        expect(after.map((rows) => rows.length)).toEqual([1, 1, 1]);
        expect(late.status()).toBe(409);
        expect(after[0][0][1]).toBe(rem ? 1 : 3);
      },
    );
}

// Hold a real snapshot of day 1 until a later session has read or saved.
async function delayCalendarList(page: Page, list: string) {
  const arrived = Promise.withResolvers<void>();
  const release = Promise.withResolvers<void>();
  const done = Promise.withResolvers<void>();
  await page.route(
    list,
    async (route) => {
      const response = await route.fetch();
      const { data } = await response.json();
      const rows = list.endsWith("/edit-snapshot")
        ? data.important_dates
        : data;
      expect(rows[0].day).toBe(1);
      arrived.resolve();
      await release.promise;
      await route.fulfill({ response });
      done.resolve();
    },
    { times: 1 },
  );
  return { arrived, release, done };
}

async function standaloneEditor(page: Page, item: string) {
  const { api, createContact, vault, token } = await setupEditor(page);
  const { path } = await createContact("Birch", 1);
  const endpoint =
    path + "/" + item + "/" + (await api(path + "/" + item))[0].id;
  const rem = item === "reminders";
  await page.goto(path);
  const section = page
    .getByRole("navigation", { name: "Contact sections" })
    .getByRole("button", {
      name: rem ? "Notes and records" : "Profile and contact",
      exact: true,
    });
  await section.click();
  const card = page.locator(".ant-card").filter({
    has: page
      .locator(".ant-card-head-title")
      .filter({ hasText: rem ? /^Reminders$/ : /^Important Dates$/ }),
  });
  const dialog = page.locator(".ant-modal:visible");
  const fields = dialog.locator(".ant-space-compact .ant-select");
  async function reopen() {
    await card.locator('[aria-label="edit"]').click();
    await expect(dialog).toHaveCSS("transform", "none");
    await expect(fields).toHaveCount(3);
    return fields.nth(2).innerText();
  }
  async function submit() {
    const response = page.waitForResponse(
      (r) => r.url().endsWith(endpoint) && r.request().method() === "PUT",
    );
    await submitCalendarEdit(dialog);
    const r = await response;
    console.log(
      item,
      "submit status",
      r.status(),
      "request",
      r.request().postDataJSON().day,
      r.request().postDataJSON().label,
    );
    return r.status();
  }
  const state = async () => {
    const [d, r, s] = await Promise.all(
      ["/dates", "/reminders", ""].map((t) =>
        api(t ? path + t : vault + "/reminders"),
      ),
    );
    return [
      d?.[0]?.day,
      r?.[0]?.day,
      s?.[0]?.next_occurrence,
      r?.length ?? 0,
      s?.length ?? 0,
    ];
  };

  return {
    path,
    endpoint,
    rem,
    card,
    dialog,
    fields,
    reopen,
    submit,
    state,
    section,
    token,
  };
}
for (const item of ["dates", "reminders"]) {
  for (const delivered of [true, false]) {
    for (const timing of ["immediate", "after loading"])
      test(
        "FreshStandaloneEditor " +
          item +
          " delivered=" +
          delivered +
          " " +
          timing,
        async ({ page }, info) => {
          let firstRequest: object | undefined;
          const {
            endpoint,
            rem,
            dialog,
            fields,
            reopen,
            submit,
            state,
            card,
            token,
            section,
          } = await standaloneEditor(page, item);
          expect(await reopen()).toBe("1");
          await pickCalendarOption(page, fields.nth(2), /^2$/);
          await page.route(
            "**/api" + endpoint,
            async (route) => {
              firstRequest = route.request().postDataJSON();
              if (delivered) {
                const r = await route.fetch();
                console.log("server accepted", r.status());
                expect(r.status()).toBe(200);
              }
              if (timing === "after loading")
                await waitForCalendarSpinner(dialog);
              await route.fulfill({
                status: 502,
                json: { success: false, error: { message: "lost reply" } },
              });
            },
            { times: 1 },
          );
          expect(await submit()).toBe(502);
          await expect(dialog.locator(".ant-btn-loading")).toHaveCount(0);
          const before = await state();
          console.log(item, "after gateway", JSON.stringify(before));
          const day = delivered ? 2 : 1;
          expect(before).toEqual(januaryEditorState(rem, day));
          await dialog.getByRole("button", { name: /cancel/i }).click();
          await expect(dialog).toBeHidden();
          await expect(card).toContainText("Jan " + day + ", 2025");
          const shown = await reopen();
          console.log(item, "reopened day", shown);
          await page.screenshot({
            path: info.outputPath("editor-reopened.png"),
          });
          // A second save would invalidate the stale list and hide a lost receipt.
          await dialog.getByRole("button", { name: /cancel/i }).click();
          await expect(dialog).toBeHidden();
          await expect(card).toContainText("Jan " + day + ", 2025");
          console.log(
            item,
            "list after closing unchanged editor",
            await card.innerText(),
          );
          await page.screenshot({
            path: info.outputPath("list-closed.png"),
            animations: "disabled",
          });
          expect(await state()).toEqual(januaryEditorState(rem, day));
          if (!rem)
            await expect(
              page.getByTestId("contact-summary-card"),
            ).toContainText("Jan " + day + ", 2025");
          expect(await reopen()).toBe(String(day));
          await dialog.locator("input.ant-input").first().fill("Birch renewed");
          expect(await submit()).toBe(200);
          await expect(dialog).toBeHidden();
          expect(firstRequest).toBeDefined();
          const replay = await page.request.put("/api" + endpoint, {
            headers: { Authorization: "Bearer " + token },
            data: firstRequest,
          });
          console.log("first request replay", item, delivered, replay.status());
          expect(replay.status()).toBe(delivered ? 200 : 409);
          if (delivered)
            expect((await replay.json()).data.label).toBe("Birch renewed");
          await page.reload();
          await expect(
            page.getByRole("navigation", { name: "Contact sections" }),
          ).toBeVisible();
          await section.click();
          await expect(card).toContainText("Birch renewed");
          const after = await state();
          console.log(item, "after label-only edit", JSON.stringify(after));
          expect.soft(shown).toBe(String(day));
          expect(after).toEqual(januaryEditorState(rem, day));
        },
      );
  }

  test(
    "reconfirm deletion after the editor refreshes " + item,
    async ({ page }, info) => {
      const { endpoint, token, card, dialog, reopen, state, rem } =
        await standaloneEditor(page, item);
      const list = "/api" + endpoint.slice(0, endpoint.lastIndexOf("/"));
      const remove = async () => {
        await card.locator('[aria-label="delete"]').click();
        await page
          .locator(".ant-popconfirm")
          .getByRole("button", { name: /ok|yes/i })
          .click();
      };
      const results: number[] = [];
      let failures = 0;
      await page.route("**/api" + endpoint, async (route) => {
        if (!results.length) {
          // Another editor commits after reservation but before DELETE.
          const updated = await page.request.put("/api" + endpoint, {
            headers: { Authorization: "Bearer " + token },
            data: {
              year: 2025,
              month: 1,
              day: 3,
              label: "Birthdate",
              date_precision: "full",
              calendar_type: "gregorian",
              ...(rem ? { type: "recurring_year" } : { remind_me: true }),
            },
          });
          expect(updated.status()).toBe(200);
          await page.route("**" + list, async (read) => {
            failures++;
            await read.fulfill({
              status: 503,
              json: { success: false, error: { message: "List offline" } },
            });
          });
        }
        const response = await route.fetch();
        results.push(response.status());
        await route.fulfill({ response });
      });
      await remove();
      await expect.poll(() => results).toEqual([409]);
      await expect.poll(() => failures).toBe(2);
      await expect(page.locator(".ant-message-error").first()).toBeVisible();
      await page.unroute("**" + list);
      expect(await reopen()).toBe("3");
      await expect(dialog).not.toHaveClass(/\bant-zoom-(appear|enter)\b/);
      await expect(dialog).toHaveCSS("opacity", "1");
      await expect(dialog.locator(".ant-space-compact .ant-select")).toHaveText([
        "2025",
        "January",
        "3",
      ]);
      await dialog.screenshot({ path: info.outputPath("recovered-editor.png") });
      await dialog.getByRole("button", { name: "Cancel" }).click();
      await expect(dialog).toBeHidden();
      await expect(card).toContainText("Jan 3, 2025");
      await card.screenshot({
        path: info.outputPath("recovered-list.png"),
        animations: "disabled",
      });
      await remove();
      await expect.poll(() => results).toEqual([409, 204]);
      await expect(card.locator('[aria-label="delete"]')).toHaveCount(0);
      const saved = await state();
      console.log(
        item,
        "delete",
        results,
        "failed reads",
        failures,
        "state",
        saved,
      );
      expect(saved).toEqual([rem ? 1 : undefined, undefined, undefined, 0, 0]);
    },
  );

  test("DelayedCalendarRemoval " + item, async ({ page }, info) => {
    const {
      endpoint,
      rem,
      card,
      dialog,
      fields,
      reopen,
      submit,
      state,
      section,
    } = await standaloneEditor(page, item);
    await card.locator('[aria-label="delete"]').click();

    await page.route(
      "**/api" + endpoint,
      async (route) => {
        if (route.request().method() !== "DELETE") {
          await route.continue();
          return;
        }

        await route.fulfill({
          status: 502,
          json: { success: false, error: { message: "gateway failure" } },
        });
      },
      { times: 1 },
    );
    const failed = page.waitForResponse(
      (r) => r.url().endsWith(endpoint) && r.request().method() === "DELETE",
    );
    await page
      .locator(".ant-popconfirm")
      .getByRole("button", { name: /ok|yes/i })
      .click();
    const late = (await failed).request();
    expect((await failed).status()).toBe(502);
    await page.reload();
    await section.click();
    expect(await reopen()).toBe("1");
    await pickCalendarOption(page, fields.nth(2), /^3$/);
    expect(await submit()).toBe(200);
    await expect(dialog).toBeHidden();
    const before = await state();
    expect(before).toEqual(januaryEditorState(rem, 3));
    const r = await page.request.fetch(late);
    await page.reload();
    const after = await state();
    console.log(
      item,
      "confirmed",
      JSON.stringify(before),
      "delayed DELETE",
      r.status(),
      "after",
      JSON.stringify(after),
    );
    await page.screenshot({ path: info.outputPath("after-late-delete.png") });
    expect(after).toEqual(januaryEditorState(rem, 3));
    expect(r.status()).toBe(409);
    await section.click();
    await card.locator('[aria-label="delete"]').click();
    const removed = page.waitForResponse(
      (r) => r.url().endsWith(endpoint) && r.request().method() === "DELETE",
    );
    await page
      .locator(".ant-popconfirm")
      .getByRole("button", { name: /ok|yes/i })
      .click();
    const accepted = await removed;
    expect(accepted.status()).toBe(204);
    expect((await page.request.fetch(accepted.request())).status()).toBe(204);
    expect(await state()).toEqual([
      rem ? 1 : undefined,
      undefined,
      undefined,
      0,
      0,
    ]);
  });
}

// The second editor reads before the first request arrives. Its label must
// not turn the displayed calendar day into an implicit reschedule.
for (const item of ["dates", "reminders"]) {
  test("label preserves in-flight reschedule " + item, async ({ page }) => {
    const { endpoint, rem, dialog, fields, reopen, submit, state } =
      await standaloneEditor(page, item);
    expect(await reopen()).toBe("1");
    await pickCalendarOption(page, fields.nth(2), /^2$/);
    const sent = page.waitForRequest(
      (r) => r.url().endsWith(endpoint) && r.method() === "PUT",
    );
    await page.route(
      "**/api" + endpoint,
      (route) =>
        route.fulfill({
          status: 502,
          json: { success: false, error: { message: "lost reply" } },
        }),
      { times: 1 },
    );
    expect(await submit()).toBe(502);
    // A response event precedes the end of the modal's saving state.
    await expect(dialog.locator(".ant-btn-loading")).toHaveCount(0);
    await dialog.getByRole("button", { name: /cancel/i }).click();
    await expect(dialog).toBeHidden();
    expect(await reopen()).toBe("1");
    await dialog.locator("input.ant-input").first().fill("Changed label");
    expect((await page.request.fetch(await sent)).status()).toBe(200);
    expect(await submit()).toBe(200);
    await expect(dialog).toBeHidden();
    expect(await state()).toEqual(januaryEditorState(rem, 2));
  });

  test("only a fresh read opens " + item, async ({ page }) => {
    const { path, card, dialog, reopen } = await standaloneEditor(page, item);
    const edit = card.locator('[aria-label="edit"]');
    await expect(edit).toBeVisible();
    const list = "**/api" + path + "/" + item;
    async function unavailable(status: number) {
      await page.route(
        list,
        (route) =>
          route.fulfill({
            status,
            json: {
              success: status === 200,
              data: [],
              error: { message: "unavailable" },
            },
          }),
        { times: 1 },
      );
      await edit.click();
      const message = page.locator(".ant-message-error").last();
      await expect(message).toBeVisible();
      await expect(dialog).toBeHidden();
      await expect(message).toBeHidden();
    }
    await unavailable(502);
    const { arrived, release, done } = await delayCalendarList(page, list);
    await edit.click();
    await arrived.promise;
    try {
      expect(await reopen()).toBe("1");
      await dialog.locator("input.ant-input").first().fill("Newest draft");
    } finally {
      release.resolve();
    }
    await done.promise;
    await expect(dialog.locator("input.ant-input").first()).toHaveValue(
      "Newest draft",
    );
    await dialog.getByRole("button", { name: /cancel/i }).click();
    await expect(dialog).toBeHidden();
    await unavailable(200);
    await expect(edit).toHaveCount(0);
  });

  test(
    "late opening cannot replace a saved " + item + " list",
    async ({ page }) => {
      const { path, card, dialog, fields, reopen, submit, state, rem } =
        await standaloneEditor(page, item);
      const { arrived, release, done } = await delayCalendarList(
        page,
        "**/api" + path + "/" + item,
      );
      await card.locator('[aria-label="edit"]').click();
      await arrived.promise;
      try {
        expect(await reopen()).toBe("1");
        await pickCalendarOption(page, fields.nth(2), /^2$/);
        expect(await submit()).toBe(200);
        await expect(dialog).toBeHidden();
        await expect(card).toContainText("Jan 2, 2025");
      } finally {
        release.resolve();
      }
      await done.promise;
      await page.waitForLoadState("networkidle");
      await expect(dialog).toBeHidden();
      await expect(card).toContainText("Jan 2, 2025");
      expect(await state()).toEqual(januaryEditorState(rem, 2));
      expect(await page.pageErrors()).toEqual([]);
    },
  );

  test(
    "a delayed list refetch cannot undo a confirmed " + item + " edit",
    async ({ page }) => {
      const {
        path,
        endpoint,
        card,
        dialog,
        fields,
        reopen,
        submit,
        state,
        rem,
      } = await standaloneEditor(page, item);
      expect(await reopen()).toBe("1");
      await pickCalendarOption(page, fields.nth(2), /^2$/);
      // Keep interception enabled until the held response has been delivered.
      // Removing the last route implicitly continues pending Chromium requests.
      let writes = 0;
      await page.route("**/api" + endpoint, async (route) => {
        expect(route.request().method()).toBe("PUT");
        expect(++writes).toBe(1);
        expect((await route.fetch()).status()).toBe(200);
        await route.fulfill({
          status: 502,
          json: { success: false, error: { message: "lost reply" } },
        });
      });
      const { arrived, release, done } = await delayCalendarList(
        page,
        "**/api" + path + "/" + item,
      );
      // Reconnect in the background, outside the independent opening read.
      await page.evaluate(() => {
        window.dispatchEvent(new Event("offline"));
        window.dispatchEvent(new Event("online"));
      });
      await arrived.promise;
      try {
        expect(await submit()).toBe(502);
        await expect(dialog.locator(".ant-btn-loading")).toHaveCount(0);
        await dialog.getByRole("button", { name: /cancel/i }).click();
        await expect(dialog).toBeHidden();
        expect(await reopen()).toBe("2");
        await dialog.getByRole("button", { name: /cancel/i }).click();
        await expect(dialog).toBeHidden();
      } finally {
        release.resolve();
      }
      await done.promise;
      await page.waitForLoadState("networkidle");
      await expect(card).toContainText("Jan 2, 2025");
      expect(await state()).toEqual(januaryEditorState(rem, 2));
    },
  );

  test("lost deletion receipt " + item, async ({ page }) => {
    const { endpoint, rem, card, state } = await standaloneEditor(page, item);
    await card.locator('[aria-label="delete"]').click();
    await page.route(
      "**/api" + endpoint,
      async (route) => {
        expect((await route.fetch()).status()).toBe(204);
        await route.fulfill({
          status: 502,
          json: { success: false, error: { message: "lost reply" } },
        });
      },
      { times: 1 },
    );
    const lost = page.waitForResponse(
      (r) => r.url().endsWith(endpoint) && r.request().method() === "DELETE",
    );
    await page
      .locator(".ant-popconfirm")
      .getByRole("button", { name: /ok|yes/i })
      .click();
    const response = await lost;
    expect(response.status()).toBe(502);
    await expect(card.locator('[aria-label="delete"]')).toHaveCount(0);
    expect((await page.request.fetch(response.request())).status()).toBe(204);
    await page.reload();
    expect(await state()).toEqual([
      rem ? 1 : undefined,
      undefined,
      undefined,
      0,
      0,
    ]);
  });
}

for (const { year, meeting } of [
  { year: 2025, meeting: false },
  { year: 2027, meeting: false },
  { year: 2027, meeting: true },
]) {
  for (const delivered of [true, false]) {
    test(`profile birthday after reopening and closing ${year} delivered=${delivered} meeting=${meeting}`, async ({
      page,
    }, info) => {
      const { api, vault, createContact, modal, open, save } =
        await setupEditor(page);
      const contact = await createContact(
        "Rowan",
        1,
        undefined,
        meeting ? "2025-01-01T00:00:00Z" : undefined,
        year,
      );
      const { path } = contact;
      // The birthday picker intentionally caps edits at today.
      await page.clock.setFixedTime(new Date("2027-01-03T12:00:00Z"));
      await page.goto(path);
      const card = page.locator(".ant-card").filter({
        has: page
          .locator(".ant-card-head-title")
          .filter({ hasText: /^Important Dates$/ }),
      });
      const summary = page.getByTestId("contact-summary-card");
      await expect(card).toContainText("Jan 1, " + year);
      await expect(summary).toContainText("Jan 1, " + year);
      let visits = 0;
      let attempts = 0;
      await page.route("**/api" + path, async (route) => {
        if (route.request().method() !== "PUT") {
          if (route.request().method() === "GET") visits++;
          return route.continue();
        }
        attempts++;
        if (delivered) expect((await route.fetch()).status()).toBe(200);
        await route.fulfill({
          status: 502,
          json: { success: false, error: { message: "Lost response" } },
        });
      });
      await open(contact);
      const selectors = modal
        .locator(".ant-form-item")
        .filter({
          has: page.locator("label").filter({ hasText: /^Birthdate$/ }),
        })
        .last()
        .locator(".ant-space-compact .ant-select");
      await selectJanuaryDay(page, selectors.nth(2), 2);
      const firstMeeting = modal
        .locator(".ant-form-item")
        .filter({
          has: page.locator("label").filter({ hasText: /^First met$/ }),
        })
        .last()
        .locator(".ant-space-compact .ant-select");
      if (meeting) await selectJanuaryDay(page, firstMeeting.nth(2), 2);
      const reply = page.waitForResponse(
        (r) => r.url().endsWith(path) && r.request().method() === "PUT",
      );
      await save.click();
      expect((await reply).status()).toBe(502);
      await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
      const day = delivered ? 2 : 1;
      async function cancel() {
        await modal.getByRole("button", { name: /cancel/i }).click();
        await expect(modal).toBeHidden();
      }
      await cancel();
      await open({ ...contact, day });
      if (meeting) {
        await expect(firstMeeting).toHaveText(["2025", "January", String(day)]);
        expect(
          (await api(path + "/edit-snapshot")).first_met_at.slice(0, 10),
        ).toBe("2025-01-0" + day);
      }
      await cancel();
      expect(attempts).toBe(1);
      expect(visits).toBe(0);
      expect(await api(path + "/dates")).toMatchObject([{ day }]);
      expect(await api(path + "/reminders")).toMatchObject([{ day }]);
      expect(await api(vault + "/reminders")).toMatchObject([
        {
          next_occurrence: expect.stringMatching(
            new RegExp("-01-0" + day + "$"),
          ),
        },
      ]);
      await page.screenshot({
        path: info.outputPath("after-profile-close.png"),
        animations: "disabled",
      });
      console.log({
        day,
        attempts,
        visits,
        list: await card.innerText(),
        summary: await summary.innerText(),
      });
      await expect.soft(card).toContainText("Jan " + day + ", " + year);
      await expect(summary).toContainText("Jan " + day + ", " + year);
      if (meeting) await expect(summary).toContainText("Jan " + day + ", 2025");
    });
  }
}

for (const trigger of ["reconnect", "favorite"] as const) {
  test(`a late detail refresh after ${trigger} cannot replace the meeting day in the edit snapshot`, async ({
    page,
  }, info) => {
    const { createContact, token, open, modal, api } = await setupEditor(page);
    const contact = await createContact(
      "Linden",
      5,
      undefined,
      "2025-01-01T00:00:00Z",
    );
    const endpoint = "/api" + contact.path;
    await page.goto(contact.path);
    const summary = page.getByTestId("contact-summary-card");
    await expect(summary).toContainText("Jan 1, 2025");
    const markFavorite = page.getByRole("button", { name: /star Favorite/i });
    const favorite = page.getByRole("button", { name: /Unfavorite/i });
    if (trigger === "reconnect") {
      await markFavorite.click();
      await expect(favorite).toBeVisible();
      await page.waitForLoadState("networkidle");
    }
    const held = Promise.withResolvers<void>();
    const release = Promise.withResolvers<void>();
    const finished = Promise.withResolvers<void>();
    await page.route(
      "**" + endpoint,
      async (route) => {
        const response = await route.fetch();
        expect((await response.json()).data.first_met_at).toMatch(
          /^2025-01-01/,
        );
        held.resolve();
        await release.promise;
        await route.fulfill({ response });
        finished.resolve();
      },
      { times: 1 },
    );
    if (trigger === "reconnect") {
      await page.evaluate(() => {
        window.dispatchEvent(new Event("offline"));
        window.dispatchEvent(new Event("online"));
      });
    } else {
      // The favorite receipt has arrived, but its detail refetch is still pending.
      await markFavorite.click();
    }
    await held.promise;
    try {
      const updated = await page.request.put(endpoint, {
        headers: { Authorization: "Bearer " + token },
        data: {
          first_name: contact.name,
          first_met_date_precision: "full",
          first_met_year: 2025,
          first_met_month: 1,
          first_met_day: 2,
        },
      });
      expect(updated.status()).toBe(200);
      await open(contact);
      await expect(summary).toContainText("Jan 2, 2025");
    } finally {
      release.resolve();
    }
    await finished.promise;
    await page.waitForLoadState("networkidle");
    const meeting = modal
      .locator(".ant-form-item")
      .filter({ has: page.locator("label").filter({ hasText: /^First met$/ }) })
      .locator(".ant-space-compact .ant-select");
    await expect(meeting).toHaveText(["2025", "January", "2"]);
    await modal.getByRole("button", { name: /cancel/i }).click();
    await expect(modal).toBeHidden();
    await expect(favorite).toBeVisible();
    expect(await api(contact.path)).toMatchObject({
      first_met_at: expect.stringMatching(/^2025-01-02/),
      is_favorite: true,
    });
    await expect(summary).toContainText("Jan 2, 2025");
    await summary.screenshot({ path: info.outputPath("meeting-summary.png") });
  });
}

test("upcoming reminders refresh the first five after delivery without navigation", async ({
  page,
}, info) => {
  const { vault } = await setupEditor(page);
  await page.clock.install();
  const once = { id: 1, label: "Parcel", type: "one_time" };
  const weekly = { id: 2, label: "Workshop", type: "recurring_week" };
  const later = ["Garden", "Rehearsal", "Lunch", "Trip", "Picnic"].map(
    (label, index) => ({
      id: index + 3,
      type: "one_time",
      label,
      next_occurrence: "2027-01-1" + (index + 1),
    }),
  );
  let delivered = false;
  let reads = 0;
  await page.route("**/api" + vault + "/reminders", async (route) => {
    expect(route.request().method()).toBe("GET");
    reads++;
    const data = delivered
      ? [{ ...weekly, next_occurrence: "2027-01-09" }, ...later, once]
      : [
          { ...once, next_occurrence: "2027-01-02" },
          { ...weekly, next_occurrence: "2027-01-02" },
          ...later,
        ];
    await route.fulfill({ json: { success: true, data } });
  });
  await page.goto(vault);
  const widget = page
    .getByText("Upcoming Reminders", { exact: true })
    .locator("xpath=ancestor::div[2]");
  await expect(widget).toContainText("Parcel");
  await expect(widget.getByText("Workshop").locator("..")).toContainText(
    "Jan 2",
  );
  await expect(widget).not.toContainText("Trip");
  await widget.screenshot({ path: info.outputPath("upcoming-before.png") });
  const initial = reads;
  delivered = true;
  await page.clock.fastForward(60_000);
  await expect(widget).not.toContainText("Parcel");
  await expect(widget.getByText("Workshop").locator("..")).toContainText(
    "Jan 9",
  );
  await expect(widget).toContainText("Trip");
  await expect(widget).not.toContainText("Picnic");
  expect(reads).toBe(initial + 1);
  await widget.screenshot({ path: info.outputPath("upcoming-after.png") });
  // The list renders the shared cache before its own mount request completes.
  // Count that read separately from any later dashboard polling.
  const listRead = page.waitForResponse(
    (res) =>
      res.url().endsWith("/api" + vault + "/reminders") &&
      res.request().method() === "GET",
  );
  await widget.getByRole("button").click();
  await expect(page).toHaveURL(vault + "/reminders");
  expect((await listRead).status()).toBe(200);
  await expect(page.getByRole("table")).toContainText("Parcel");
  const left = reads;
  expect(left).toBe(initial + 2);
  await page.clock.fastForward(120_000);
  await page.waitForLoadState("networkidle");
  expect(reads).toBe(left);
});

test("late profile opening cannot restore a removed birthday or replace a draft", async ({
  page,
}) => {
  const { api, token, createContact, firstName, modal } =
    await setupEditor(page);
  const { path } = await createContact("Juniper", 1);
  const [birthday] = await api(path + "/dates");
  await page.goto(path);
  const summary = page.getByTestId("contact-summary-card");
  await expect(summary).toContainText("Jan 1, 2025");
  await page.getByRole("button", { name: /star Favorite/i }).click();
  const favorite = page.getByRole("button", { name: /Unfavorite/i });
  await expect(favorite).toBeVisible();
  const edit = page
    .getByRole("button", { name: "edit Edit", exact: true })
    .first();
  const { arrived, release, done } = await delayCalendarList(
    page,
    "**/api" + path + "/edit-snapshot",
  );
  await edit.click();
  await arrived.promise;
  try {
    const removed = await page.request.delete(
      "/api" + path + "/dates/" + birthday.id,
      { headers: { Authorization: "Bearer " + token } },
    );
    expect(removed.ok()).toBe(true);
    await edit.click();
    await expect(firstName).toHaveValue("Juniper");
    await firstName.fill("Unsaved");
  } finally {
    release.resolve();
  }
  await done.promise;
  await page.waitForLoadState("networkidle");
  await expect(firstName).toHaveValue("Unsaved");
  await modal.getByRole("button", { name: /cancel/i }).click();
  await expect(modal).toBeHidden();
  await expect(favorite).toBeVisible();
  // Removing the only summary field hides the entire read-only card.
  await expect(summary).toHaveCount(0);
  await expect(page.getByText("Jan 1, 2025", { exact: true })).toHaveCount(0);
  expect(await api(path + "/dates")).toEqual([]);
  expect(await api(path + "/reminders")).toEqual([]);
});

test.describe("civil first meeting", () => {
  test.use({ timezoneId: "Asia/Shanghai" });
  test("reopen after creation and update", async ({ page }, info) => {
    const { api, createContact, open, modal, save, token } =
      await setupEditor(page);
    const contact = await createContact(
      "Cypress",
      5,
      undefined,
      "2025-01-01T00:00:00Z",
    );
    for (const input of [
      undefined,
      { first_met_at: "2025-01-01T00:00:00+08:00" },
      {
        first_met_date_precision: "full",
        first_met_year: 2025,
        first_met_month: 1,
        first_met_day: 1,
      },
    ]) {
      if (input) {
        const result = await page.request.put("/api" + contact.path, {
          headers: { Authorization: "Bearer " + token },
          data: { first_name: contact.name, ...input },
        });
        expect(result.status()).toBe(200);
      }
      const reloaded = await api(contact.path);
      console.log("first met", input, reloaded.first_met_at);
      await page.goto(contact.path);
      await expect
        .soft(page.getByTestId("contact-summary-card"))
        .toContainText("Jan 1, 2025");
      await open(contact);
      const met = modal
        .locator(".ant-form-item")
        .filter({
          has: page.locator("label").filter({ hasText: /^First met$/ }),
        })
        .last()
        .locator(".ant-space-compact .ant-select");
      await expect(met).toHaveCount(3);
      await page.screenshot({
        path: info.outputPath("first-meeting-after-save.png"),
        animations: "disabled",
      });
      expect
        .soft(await met.allTextContents())
        .toEqual(["2025", "January", "1"]);
      await modal.getByRole("button", { name: /cancel/i }).click();
      await expect(modal).toBeHidden();
      expect(reloaded.first_met_at.slice(0, 10)).toBe("2025-01-01");
      await open(contact);
      await save.click();
      await expect(modal).toBeHidden();
      expect((await api(contact.path)).first_met_at.slice(0, 10)).toBe(
        "2025-01-01",
      );
    }
  });
});

test.describe("profile dates shared by contact actions", () => {
  test.use({ timezoneId: "Asia/Shanghai" });

  for (const concurrent of [false, true]) {
    test(
      "promoting relationship preserves profile concurrent=" + concurrent,
      async ({ page }, info) => {
        const { api, token, contacts, birthdate, vault } =
          await setupEditor(page);
        const input = {
          first_name: "Fir",
          listed: false,
          needs_verification: true,
          first_met_at: "2025-01-01T13:30:00Z",
          last_talked_to: "2026-11-02T02:10:00Z",
          stay_in_touch_frequency_days: 7,
        };
        const c = await api(contacts, input);
        const path = contacts + "/" + c.id;
        await api(path + "/dates", {
          year: 1992,
          month: 4,
          day: 11,
          label: "Birthdate",
          date_precision: "full",
          calendar_type: "gregorian",
          contact_important_date_type_id: birthdate.id,
          remind_me: true,
        });
        await page.goto(path);
        const button = page.getByRole("button", {
          name: "Add to contacts",
          exact: true,
        });
        await expect(button).toBeVisible();
        await page.waitForLoadState("networkidle");
        if (concurrent) {
          const result = await page.request.put("/api" + path, {
            headers: { Authorization: "Bearer " + token },
            data: {
              ...input,
              first_name: "Pine",
              first_met_at: "2025-01-02T00:00:00Z",
              last_talked_to: "2026-11-05T02:10:00Z",
            },
          });
          expect(result.status()).toBe(200);
        }
        const before = await api(path);
        const dates = await api(path + "/dates"),
          reminders = await api(path + "/reminders");
        expect(dates).toMatchObject([{ day: 11, month: 4 }]);
        expect(reminders).toMatchObject([{ day: 11, month: 4 }]);
        expect(Date.parse(before.first_met_at)).toBe(
          Date.parse(concurrent ? "2025-01-02T00:00:00Z" : input.first_met_at),
        );
        expect(Date.parse(before.last_talked_to)).toBe(
          Date.parse(
            concurrent ? "2026-11-05T02:10:00Z" : input.last_talked_to,
          ),
        );
        expect(Date.parse(before.stay_in_touch_trigger_date)).toBe(
          Date.parse(before.last_talked_to) + 7 * 86400000,
        );
        const response = page.waitForResponse(
          (r) =>
            r.request().method() === "PUT" && r.url().endsWith("/api" + path),
        );
        await button.click();
        const op = await response;
        expect(op.status()).toBe(200);
        await expect(button).toBeHidden();
        await page.screenshot({ path: info.outputPath("promoted.png") });
        const after = await api(path);
        expect(after.listed).toBe(true);
        expect(after.needs_verification).toBe(false);
        console.log(
          "promotion",
          op.request().postDataJSON(),
          after.first_met_at,
          after.last_talked_to,
          after.stay_in_touch_trigger_date,
        );
        for (const field of [
          "first_name",
          "first_met_date_precision",
          "first_met_at",
          "last_talked_to",
          "stay_in_touch_trigger_date",
        ]) {
          expect.soft(after[field], field).toBe(before[field]);
        }
        expect.soft(op.request().postDataJSON()).toEqual({
          listed: true,
          needs_verification: false,
          changed_fields: ["listed", "needs_verification"],
        });
        expect(await api(path + "/dates")).toEqual(dates);
        expect(await api(path + "/reminders")).toEqual(reminders);
        expect(await api(vault + "/reminders")).toMatchObject([
          { next_occurrence: expect.stringMatching(/-04-11$/) },
        ]);
      },
    );
  }

  for (const order of ["mount-late", "mount-complete", "snapshot-fails"]) {
    test("profile first read " + order, async ({ page }, info) => {
      // Allocate another real template before this account. The fallback and
      // the loaded template must have different IDs to exercise remount.
      await setupEditor(page, false);
      const { createContact, firstName, modal } = await setupEditor(page);
      const c = await createContact("Iris", 1);
      const endpoint = "**/api" + c.path;
      const tabs = Promise.withResolvers<void>(),
        held = Promise.withResolvers<void>(),
        calendar = Promise.withResolvers<void>(),
        snap = Promise.withResolvers<void>(),
        gotSnap = Promise.withResolvers<void>();
      let reads = 0,
        intercept = false;
      const failing = order === "snapshot-fails";
      await page.route(endpoint + "/tabs", async (route) => {
        const response = await route.fetch();
        expect(response.status()).toBe(200);
        if (!failing) await tabs.promise;
        await route.fulfill({ response });
      });
      await page.route(endpoint + "/dates", async (route) => {
        const n = ++reads;
        const response = await route.fetch();
        expect((await response.json()).data).toMatchObject([{ day: 1 }]);
        console.log(order, "birthday read", n, "held", failing || intercept);
        if (failing || intercept) {
          held.resolve();
          await calendar.promise;
        }
        await route.fulfill({ response });
      });
      await page.route(endpoint + "/edit-snapshot", async (route) => {
        const response = await route.fetch();
        expect((await response.json()).data.important_dates[0].day).toBe(1);
        gotSnap.resolve();
        await snap.promise;
        if (failing)
          await route.fulfill({
            status: 502,
            json: {
              success: false,
              error: { message: "Snapshot unavailable" },
            },
          });
        else await route.fulfill({ response });
      });
      try {
        await page.goto(c.path);
        const edit = page
          .getByRole("button", { name: "edit Edit", exact: true })
          .first();
        const list = page
          .locator(".ant-card")
          .filter({ hasText: "Important Dates" })
          .first();
        await expect(edit).toBeVisible();
        if (failing) {
          await held.promise;
          await expect(
            page.getByRole("navigation", { name: "Contact sections" }),
          ).toBeVisible();
        } else await expect(list).toContainText("Jan 1, 2025");
        await edit.click();
        await gotSnap.promise;
        if (!failing) {
          intercept = true;
          tabs.resolve();
          await expect.poll(() => reads).toBeGreaterThanOrEqual(2);
          await held.promise;
          if (order === "mount-complete") {
            const done = page.waitForResponse((r) =>
              r.url().endsWith(c.path + "/dates"),
            );
            calendar.resolve();
            await done;
            await page.evaluate(
              () =>
                new Promise<void>((done) =>
                  requestAnimationFrame(() =>
                    requestAnimationFrame(() => done()),
                  ),
                ),
            );
          }
        }
        snap.resolve();
        const error = page.locator(".ant-message-error");
        await expect(modal.or(error).first()).toBeVisible();
        console.log(
          order,
          "dialog",
          await modal.count(),
          "error",
          await error.allTextContents(),
        );
        if (failing) {
          await expect(modal).toBeHidden();
        } else {
          expect(await error.count()).toBe(0);
          await expect(firstName).toHaveValue("Iris");
          await expect(
            modal
              .locator(".ant-form-item")
              .filter({
                has: page.locator("label").filter({ hasText: /^Birthdate$/ }),
              })
              .last()
              .locator(".ant-space-compact .ant-select"),
          ).toHaveText(["2025", "January", "1"]);
          await modal.getByRole("button", { name: /cancel/i }).click();
          await expect(modal).toBeHidden();
        }
        calendar.resolve();
        await page.waitForLoadState("networkidle");
        await page.screenshot({ path: info.outputPath("opening.png") });
        await expect(list).toContainText("Jan 1, 2025");
        await expect(page.getByTestId("contact-summary-card")).toContainText(
          "Jan 1, 2025",
        );
      } finally {
        calendar.resolve();
        tabs.resolve();
        snap.resolve();
      }
    });
  }
});

test.describe("first meeting instants in the viewer's zone", () => {
  test.use({ timezoneId: "Asia/Kathmandu" });

  test("editing another field preserves the historical instant", async ({
    page,
  }, info) => {
    const { api, token, createContact, open, modal, save, firstName } =
      await setupEditor(page);
    const preferences = await page.request.put("/api/settings/preferences", {
      headers: { Authorization: "Bearer " + token },
      data: { timezone: "America/New_York", date_format: "YYYY-MM-DD" },
    });
    expect(preferences.ok()).toBe(true);
    const instant = "2025-01-01T02:00:00.123456Z";
    const contact = await createContact("Juniper", 5, undefined, instant);
    await page.goto(contact.path);
    const summary = page.getByTestId("contact-summary-card");
    await expect(summary).toContainText("2024-12-31");
    await open(contact);
    const met = modal
      .locator(".ant-form-item")
      .filter({
        has: page.locator("label").filter({ hasText: /^First met$/ }),
      })
      .last()
      .locator(".ant-space-compact .ant-select");
    await expect(met).toHaveText(["2024", "December", "31"]);
    await page.screenshot({
      path: info.outputPath("meeting-in-editor.png"),
      animations: "disabled",
    });
    await firstName.fill("Evergreen");
    await save.click();
    await expect(modal).toBeHidden();
    const reloaded = await api(contact.path);
    expect(reloaded.first_name).toBe("Evergreen");
    expect(Date.parse(reloaded.first_met_at)).toBe(Date.parse(instant));
    expect(reloaded.first_met_at).toContain(".123456");
    await page.reload();
    await expect(summary).toContainText("2024-12-31");
    expect(await page.pageErrors()).toEqual([]);
  });
});
for (const target of ["dates", "reminders", "linked"]) {
  test(
    "retry committed deletion from the same list " + target,
    async ({ page }, info) => {
      const { api, createContact, vault } = await setupEditor(page);
      const date = target === "dates";
      const path =
        target === "reminders"
          ? vault +
            "/contacts/" +
            (await api(vault + "/contacts", { first_name: "Birch" })).id
          : (await createContact("Birch", 1)).path;
      if (target === "reminders")
        await api(path + "/reminders", {
          label: "Visit",
          type: "one_time",
          year: 2030,
          month: 4,
          day: 11,
          calendar_type: "gregorian",
        });

      const list = path + (date ? "/dates" : "/reminders");
      const endpoint = "/api" + list + "/" + (await api(list))[0].id;
      const keys: string[] = [];
      const statuses: number[] = [];
      // A successful reconciliation removes the row. Retrying from this
      // list is possible only if the outage also affects its refresh.
      let failedReads = 0;
      await page.route("**/api" + list, async (route) => {
        if (statuses.length !== 1 || route.request().method() !== "GET")
          return route.continue();
        failedReads++;
        await route.abort("failed");
      });
      await page.route("**" + endpoint, async (route) => {
        if (route.request().method() !== "DELETE") return route.continue();
        keys.push(route.request().headers()["idempotency-key"]);
        const response = await route.fetch();
        statuses.push(response.status());
        if (keys.length === 1) return route.abort("failed");
        await route.fulfill({ response });
      });
      await page.goto(path);
      const nav = page.getByRole("navigation", { name: "Contact sections" });
      const profile = nav.getByRole("button", {
        name: "Profile and contact",
        exact: true,
      });
      if (target === "linked") {
        await profile.click();
        await expect(
          page.locator(".ant-card").filter({ hasText: "Important Dates" }),
        ).toContainText("Jan 1, 2025");
      }
      await (
        date
          ? profile
          : nav.getByRole("button", { name: "Notes and records", exact: true })
      ).click();
      const card = page
        .locator(".ant-card")
        .filter({ hasText: date ? "Important Dates" : "Reminders" });
      const remove = card.locator('[aria-label="delete"]');
      async function confirm() {
        await remove.click();
        await page.locator(".ant-popconfirm:visible .ant-btn-primary").click();
        await expect(page.locator(".ant-popconfirm:visible")).toHaveCount(0);
      }
      const lost = page.waitForEvent(
        "requestfailed",
        (r) => r.method() === "DELETE" && r.url().endsWith(endpoint),
      );
      await confirm();
      await lost;
      await expect(page.locator(".ant-message-error")).toBeVisible();
      expect(statuses).toEqual([204]);
      expect(failedReads).toBeGreaterThan(0);
      await expect(remove).toBeVisible();
      expect(keys[0]).toBeTruthy();
      expect(await api(list)).toHaveLength(0);
      expect(await api(path + "/reminders")).toHaveLength(0);
      const retry = page.waitForResponse(
        (r) => r.request().method() === "DELETE" && r.url().endsWith(endpoint),
      );
      await confirm();
      await (await retry).finished();
      console.log(
        target,
        "DELETE results",
        statuses,
        "same reservation",
        keys[0] === keys[1],
      );
      expect.soft(statuses).toEqual([204, 204]);
      expect.soft(keys).toEqual([keys[0], keys[0]]);
      await expect(remove).toHaveCount(0);
      await card.screenshot({
        path: info.outputPath("confirmed-deletion.png"),
        animations: "disabled",
      });
      expect(await api(vault + "/reminders")).toHaveLength(0);
      const days = await api(path + "/dates");
      const calendar = await api(vault + "/calendar");
      expect(calendar.reminders).toEqual([]);
      expect(calendar.important_dates).toMatchObject(
        target === "linked" ? [{ id: days[0].id, day: 1, month: 1 }] : [],
      );
      if (target === "linked") {
        expect(days).toHaveLength(1);
        expect(days[0]).toMatchObject({ day: 1, remind_me: false });
        await profile.click();
        await page
          .locator(".ant-card")
          .filter({ hasText: "Important Dates" })
          .locator('[aria-label="edit"]')
          .click();
        await expect(
          page.locator(".ant-modal:visible").getByRole("switch").first(),
        ).toHaveAttribute("aria-checked", "false");
      } else expect(days).toHaveLength(0);
    },
  );
}

for (const item of ["dates", "reminders"]) {
  test(
    "confirm deletion after seeing a concurrent edit " + item,
    async ({ page }) => {
      const { path, endpoint, rem, card, token, state } =
        await standaloneEditor(page, item);
      const headers = { Authorization: "Bearer " + token };
      const list = "/api" + path + "/" + item;
      const original = (
        await (await page.request.get(list, { headers })).json()
      ).data[0];
      const confirmed = { ...original, day: 3 };
      const url = "/api" + endpoint;
      // The other editor commits only after DELETE has acquired its position
      // in the server's edit order. The original page never reloads.
      await page.route(
        "**" + url,
        async (route) => {
          expect(route.request().method()).toBe("DELETE");
          const edit = await page.request.put(url, {
            headers,
            data: confirmed,
          });
          expect(edit.status()).toBe(200);
          expect(await state()).toEqual(januaryEditorState(rem, 3));
          await route.continue();
        },
        { times: 1 },
      );
      const remove = card.locator('[aria-label="delete"]');
      async function confirm() {
        await remove.click();
        const deleted = page.waitForResponse(
          (r) => r.request().method() === "DELETE" && r.url().endsWith(url),
        );
        await page.locator(".ant-popconfirm:visible .ant-btn-primary").click();
        return deleted;
      }
      const refused = await confirm();
      expect(refused.status()).toBe(409);
      const oldKey = refused.request().headers()["idempotency-key"];
      expect(oldKey).toBeTruthy();
      await expect(page.locator(".ant-message-error")).toBeVisible();
      await expect(card).toContainText("Jan 3");
      expect(await state()).toEqual(januaryEditorState(rem, 3));
      const accepted = await confirm();
      expect(accepted.status()).toBe(204);
      const newKey = accepted.request().headers()["idempotency-key"];
      expect(newKey).toBeTruthy();
      expect(newKey).not.toBe(oldKey);
      await expect(remove).toHaveCount(0);
      expect(await state()).toEqual([
        rem ? 1 : undefined,
        undefined,
        undefined,
        0,
        0,
      ]);
      const replacement = await page.request.post(list, {
        headers,
        data: confirmed,
      });
      expect(replacement.status()).toBe(201);
      const id = (await replacement.json()).data.id;
      expect(id).not.toBe(original.id);
      expect((await page.request.fetch(accepted.request())).status()).toBe(204);
      const late = await page.request.fetch(refused.request());
      expect([409, 404]).toContain(late.status());
      expect(
        (await (await page.request.get(list, { headers })).json()).data,
      ).toMatchObject([{ id, day: 3 }]);
      expect(await state()).toEqual(januaryEditorState(rem, 3));
      console.log(
        item,
        "conflict",
        refused.status(),
        "fresh key",
        newKey !== oldKey,
        "replacement",
        id,
        "old request",
        late.status(),
      );
    },
  );
}

for (const scenario of ["default", "custom", "unsent"]) {
  test(
    "retry built-in date label after lost reply " + scenario,
    async ({ page }, info) => {
      const { api, contacts, vault, birthdate } = await setupEditor(page);
      const deceased = (await api(vault + "/settings/dateTypes")).find(
        (type: { internal_type: string }) =>
          type.internal_type === "deceased_date",
      );
      const { id } = await api(contacts, { first_name: "Willow" });
      const path = contacts + "/" + id;
      await page.goto(path);
      await page
        .getByRole("navigation", { name: "Contact sections" })
        .getByRole("button", { name: "Profile and contact", exact: true })
        .click();
      const card = page
        .locator(".ant-card")
        .filter({ hasText: "Important Dates" });
      await card.getByRole("button", { name: /add/i }).click();
      const dialog = page.locator(".ant-modal:visible");
      const label = dialog.locator("input.ant-input").first();
      const select = dialog
        .locator(".ant-form-item")
        .filter({ hasText: "Date Type" })
        .locator(".ant-select");
      async function choose(name: string, text = "") {
        await select.click();
        const dropdown = page.locator(".ant-select-dropdown:visible");
        await expect(dropdown).toHaveCSS("transform", "none");
        await dropdown.getByText(name, { exact: true }).click();
        await expect(label).toHaveValue(name);
        await label.fill(text);
        await expect(dropdown).toBeHidden();
      }
      await expect(dialog).toHaveCSS("transform", "none");
      await choose("Birthdate");
      const submit = dialog.locator(".ant-modal-footer .ant-btn-primary");
      const delivered = scenario !== "unsent";
      const failed = failOnce(page, path + "/dates", "POST", delivered);
      await submit.click();
      await failed;
      await expect(dialog.locator(".ant-btn-loading")).toHaveCount(0);
      const first = await api(path + "/dates");
      expect(first).toHaveLength(delivered ? 1 : 0);
      if (delivered) {
        expect(first[0]).toMatchObject({
          label: "Birthdate",
          contact_important_date_type_id: birthdate.id,
        });
      }

      const custom = scenario === "custom" ? "Memorial" : "";
      await choose("Deceased date", custom);
      const saved = page.waitForResponse(
        (r) =>
          r
            .url()
            .endsWith(path + "/dates" + (delivered ? "/" + first[0].id : "")) &&
          r.request().method() === (delivered ? "PUT" : "POST"),
      );
      await submit.click();
      const response = await saved;
      expect(response.status()).toBe(delivered ? 200 : 201);
      await expect(dialog).toBeHidden();
      await page.reload();
      const expected = custom || "Deceased date";
      const final = await api(path + "/dates");
      expect(final).toHaveLength(1);
      expect(final[0]).toMatchObject({
        ...(delivered && { id: first[0].id }),
        contact_important_date_type_id: deceased.id,
        label: expected,
      });
      expect(await api(path + "/reminders")).toMatchObject([
        { label: expected },
      ]);
      if (delivered)
        expect(response.request().postDataJSON().changed_fields.sort()).toEqual(
          ["contact_important_date_type_id", "label"],
        );
      await expect(
        card.getByText(expected, { exact: true }).first(),
      ).toBeVisible();
      await card.screenshot({ path: info.outputPath("confirmed-date.png") });
    },
  );
}

test("reload date preferences without discarding a new contact", async ({
  page,
}, info) => {
  const { contacts, token } = await setupEditor(page);
  const prefs = "/api/settings/preferences";
  const settings = await page.request.put(prefs, {
    headers: { Authorization: "Bearer " + token },
    data: { timezone: "Asia/Tokyo" },
  });
  expect((await settings.json()).data.timezone).toBe("Asia/Tokyo");
  await page.clock.setFixedTime(new Date("2026-06-14T16:00:00Z"));
  let unavailable = true;
  await page.route(prefs, (route) =>
    unavailable
      ? route.fulfill({
          status: 503,
          json: {
            success: false,
            error: { message: "Preferences unavailable" },
          },
        })
      : route.continue(),
  );
  await page.goto(contacts + "/create");
  const name = page.getByPlaceholder("First name");
  await name.fill("Iris");
  const meeting = page
    .locator(".ant-form-item")
    .filter({
      has: page
        .locator("label")
        .filter({ hasText: /^First met(?:\s*\(optional\))?$/ }),
    })
    .last();
  const today = meeting.getByRole("button", { name: "Today" });
  const reload = meeting.getByRole("button", { name: /Reload.*Preferences/ });
  await expect(reload).toBeVisible();
  await expect(today).toHaveCount(0);
  await meeting.screenshot({ path: info.outputPath("preferences-retry.png") });
  unavailable = false;
  await reload.click();
  await today.click();
  await expect(meeting.locator(".ant-space-compact .ant-select")).toHaveText([
    "2026",
    "June",
    "15",
  ]);
  await expect(name).toHaveValue("Iris");
});

test.describe("Important date precision", () => {
  test.use({ timezoneId: "America/Los_Angeles" });
  test("expanding a saved month waits for the viewer day", async ({ page }) => {
    const { api, token, contacts } = await setupEditor(page);
    const prefs = "/api/settings/preferences";
    const settings = await page.request.put(prefs, {
      headers: { Authorization: "Bearer " + token },
      data: { timezone: "Asia/Tokyo", date_format: "YYYY-MM-DD" },
    });
    expect((await settings.json()).data.timezone).toBe("Asia/Tokyo");
    const path =
      contacts + "/" + (await api(contacts, { first_name: "Rose" })).id;
    const entry = await api(path + "/dates", {
      label: "Graduation",
      calendar_type: "gregorian",
      date_precision: "month",
      year: 2020,
      month: 8,
    });
    const gate = Promise.withResolvers<void>();
    await page.clock.setFixedTime(new Date("2026-06-14T16:00:00Z"));
    await page.route(prefs, async (route) => {
      await gate.promise;
      await route.continue();
    });
    const card = page
      .locator(".ant-card")
      .filter({ hasText: "Important Dates" });
    const edit = card.getByRole("button", { name: /edit/i });
    const modal = page.locator(".ant-modal:visible");
    const fields = modal.locator(".ant-space-compact .ant-select");
    const ready = page.waitForResponse(prefs);
    try {
      await page.goto(path);
      await page.getByRole("button", { name: "Profile and contact" }).click();
      await expect(edit).toBeVisible();
      // A premature opening captures the fallback zone even after preferences arrive.
      if (await edit.isEnabled()) {
        await edit.click();
        await expect(fields).toHaveText(["2020", "August"]);
      }
    } finally {
      gate.resolve();
    }
    expect((await ready).ok()).toBe(true);
    if (!(await modal.isVisible())) await edit.click();
    await expect(fields).toHaveText(["2020", "August"]);
    await modal.getByText("Full date", { exact: true }).click();
    await expect(fields).toHaveCount(3);
    const selected = await fields.allTextContents();
    const update = page.waitForResponse(
      (r) =>
        r.url().endsWith("/api" + path + "/dates/" + entry.id) &&
        r.request().method() === "PUT",
    );
    await modal.getByRole("button", { name: /ok/i }).click();
    expect((await update).status()).toBe(200);
    const [stored] = await api(path + "/dates");
    expect({
      selected,
      year: stored.year,
      month: stored.month,
      day: stored.day,
    }).toEqual({
      selected: ["2020", "August", "15"],
      year: 2020,
      month: 8,
      day: 15,
    });
  });
});

for (const [browser, timezone, today] of [
  ["America/Los_Angeles", "Asia/Tokyo", 15],
  ["Asia/Tokyo", "America/Los_Angeles", 14],
  ["Asia/Tokyo", "Asia/Tokyo", 15],
] as const) {
  test.describe(`important date in ${timezone} from ${browser}`, () => {
    test.use({ timezoneId: browser });
    test("saves the untouched viewer day and schedules its reminder", async ({
      page,
    }, info) => {
      const { api, contacts, token, vault } = await setupEditor(page);
      const preferences = "/api/settings/preferences";
      const prefs = await page.request.put(preferences, {
        headers: { Authorization: "Bearer " + token },
        data: { timezone, date_format: "YYYY-MM-DD" },
      });
      expect((await prefs.json()).data.timezone).toBe(timezone);
      const contact = await api(contacts, { first_name: "Lily" });
      const path = contacts + "/" + contact.id;
      await page.clock.setFixedTime(new Date("2026-06-14T16:00:00Z"));
      const gate = Promise.withResolvers<void>();
      const loading = page.waitForRequest(preferences);
      await page.route(preferences, async (route) => {
        await gate.promise;
        await route.continue();
      });
      const profile = page.getByRole("button", { name: "Profile and contact" });
      const card = page
        .locator(".ant-card")
        .filter({ hasText: "Important Dates" });
      const add = card.getByRole("button", { name: /add/i });
      try {
        await page.goto(path);
        await loading;
        await profile.click();
        await expect(add).toBeVisible();
        expect.soft(await add.isEnabled()).toBe(false);
      } finally {
        gate.resolve();
      }
      await add.click();
      const modal = page.locator(".ant-modal:visible");
      await expect(modal).toHaveCSS("transform", "none");
      const fields = modal.locator(".ant-space-compact .ant-select");
      await expect(fields).toHaveCount(3);
      const initial = await fields.allTextContents();
      await selectBirthdateType(page, modal);
      await expect(modal.getByRole("switch")).toBeChecked();
      await expect(page.locator(".ant-select-dropdown:visible")).toHaveCount(0);
      await modal.screenshot({ path: info.outputPath("default-birthday.png") });

      const endpoint = "/api" + path + "/dates";
      const loseReceipt = browser === timezone;
      const writes: string[] = [];
      await page.route(endpoint, async (route) => {
        if (route.request().method() !== "POST") return route.continue();
        writes.push(route.request().postDataJSON().submission_id);
        if (!loseReceipt || writes.length !== 1) return route.continue();
        expect((await route.fetch()).status()).toBe(201);
        await route.fulfill({
          status: 502,
          json: { success: false, error: { message: "Lost response" } },
        });
      });
      async function submit() {
        const saved = page.waitForResponse(
          (r) => r.url().endsWith(endpoint) && r.request().method() === "POST",
        );
        await modal.getByRole("button", { name: /ok/i }).click();
        return saved;
      }
      if (loseReceipt) {
        expect((await submit()).status()).toBe(502);
        await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
        expect(await api(path + "/dates")).toMatchObject([{ day: today }]);
      }
      const saved = await submit();
      expect(saved.status()).toBe(201);
      await expect(modal).toBeHidden();
      expect(writes[0]).toBeTruthy();
      expect(writes).toEqual(
        loseReceipt ? [writes[0], writes[0]] : [writes[0]],
      );
      const date = { year: 2026, month: 6, day: today };
      const birthday = { ...date, remind_me: true };
      const stored = await api(path + "/dates");
      const reminders = await api(path + "/reminders");
      const pending = await api(vault + "/reminders");
      expect.soft(initial).toEqual(["2026", "June", String(today)]);
      expect.soft(saved.request().postDataJSON()).toMatchObject(birthday);
      expect.soft((await saved.json()).data).toMatchObject(birthday);
      expect.soft(stored).toMatchObject([birthday]);
      expect.soft(reminders).toMatchObject([date]);
      expect.soft(pending).toMatchObject([
        {
          next_occurrence: expect.stringMatching(
            new RegExp("-06-" + today + "$"),
          ),
        },
      ]);
      await page.reload();
      await profile.click();
      await expect(
        card.getByText("2026-06-" + today, { exact: true }),
      ).toBeVisible();
      await card.getByRole("button", { name: /edit/i }).click();
      await expect(fields).toHaveText(["2026", "June", String(today)]);
      await expect(modal.getByRole("switch")).toBeChecked();
    });
  });

  test.describe(`first meeting in ${timezone} from ${browser}`, () => {
    test.use({ timezoneId: browser });
    for (const action of ["create", "edit"]) {
      test(`${action} uses the viewer's last selectable day and saves Today`, async ({
        page,
      }, info) => {
        const { api, contacts, createContact, modal, open, save, token } =
          await setupEditor(page);
        const preferences = "/api/settings/preferences";
        const response = await page.request.put(preferences, {
          headers: { Authorization: "Bearer " + token },
          data: { timezone, date_format: "YYYY-MM-DD" },
        });
        expect(response.ok()).toBeTruthy();
        // The viewer and the browser can be on different sides of midnight.
        await page.clock.setFixedTime(new Date("2026-06-14T16:00:00Z"));
        const editing = action === "edit";
        const form = editing ? modal : page;
        const field = form
          .locator(".ant-form-item")
          .filter({
            has: page
              .locator("label")
              .filter({ hasText: /^First met(?:\s*\(optional\))?$/ }),
          })
          .last();
        const selects = field.locator(".ant-space-compact .ant-select");
        const button = field.getByRole("button", { name: "Today" });
        let path = contacts;
        if (editing) {
          const contact = await createContact(
            "Iris",
            1,
            undefined,
            "2026-06-12T15:30:00Z",
          );
          path = contact.path;
          await page.goto(path);
          await open(contact);
          await expect(selects).toHaveText(["2026", "June", String(today - 2)]);
        } else {
          const gate = Promise.withResolvers<void>();
          await page.route(preferences, async (route) => {
            await gate.promise;
            await route.continue();
          });
          try {
            await page.goto(contacts + "/create");
            await expect(
              page.getByText("How you met", { exact: true }),
            ).toBeVisible();
            await page.getByPlaceholder("First name").fill("Iris");
            expect
              .soft((await button.isVisible()) && (await button.isEnabled()))
              .toBe(false);
          } finally {
            gate.resolve();
          }
        }
        await button.click();
        await expect(selects.first()).toHaveText("2026");
        const selected = (await selects.allTextContents()).map((part) =>
          part.trim(),
        );
        await selects.last().click();
        const dropdown = page.locator(".ant-select-dropdown:visible");
        await expect(dropdown).toHaveCSS("transform", "none");
        const last = dropdown.getByRole("option").last();
        const limit = await last.innerText();
        await last.click();
        await expect(dropdown).toBeHidden();
        await button.click();
        await field.screenshot({
          path: info.outputPath("first-met.png"),
          animations: "disabled",
        });
        const write = page.waitForResponse(
          (res) =>
            new URL(res.url()).pathname === "/api" + path &&
            res.request().method() === (editing ? "PUT" : "POST"),
        );
        if (editing) await save.click();
        else
          await page.getByRole("button", { name: /create contact/i }).click();
        const saved = await write;
        expect(saved.ok()).toBeTruthy();
        const body = saved.request().postDataJSON();
        const persisted = await api(
          contacts + "/" + (await saved.json()).data.id,
        );
        const day = `2026-06-${today}`;
        expect({
          selected,
          limit,
          submitted: body.first_met_at,
          stored: new Date(persisted.first_met_at).toISOString(),
          instant: persisted.first_met_is_instant,
        }).toEqual({
          selected: ["2026", "June", String(today)],
          limit: String(today),
          submitted: day + "T00:00:00Z",
          stored: day + "T00:00:00.000Z",
          instant: false,
        });
        if (editing) expect(body.changed_fields).toContain("first_met_at");
        await expect(modal).toBeHidden();
        await expect(page.getByTestId("contact-summary-card")).toContainText(
          day,
        );
      });
    }
  });
}

for (const first of ["contact", "preferences"]) {
  test(`first meeting uses the viewer day when ${first} arrives first`, async ({
    page,
  }, info) => {
    const { token, api, createContact, modal, firstName, save } =
      await setupEditor(page);
    const instant = "2026-01-01T18:00:00Z";
    const contact = await createContact("Orchid", 5, undefined, instant);
    const preferences = await page.request.put("/api/settings/preferences", {
      headers: { Authorization: "Bearer " + token },
      data: { timezone: "Asia/Shanghai", date_format: "YYYY-MM-DD" },
    });
    expect(preferences.ok()).toBeTruthy();
    const prefs = "/api/settings/preferences";
    const detail = "/api" + contact.path;
    const [early, late] =
      first === "contact" ? [detail, prefs] : [prefs, detail];
    const gate = Promise.withResolvers<void>();
    await page.route(late, async (route) => {
      await gate.promise;
      await route.continue();
    });
    const ready = page.waitForResponse(
      (res) => new URL(res.url()).pathname === early && res.ok(),
    );
    const summary = page.getByTestId("contact-summary-card");
    const edit = page
      .getByRole("button", { name: "edit Edit", exact: true })
      .first();
    try {
      await page.goto(contact.path);
      await ready;
      if (first === "contact") {
        await expect(summary).toBeVisible();
        await expect(edit).toBeVisible();
        // Attempt to open before the zone is available. A premature
        // snapshot would keep the UTC date even after the detail updates.
        if (await edit.isEnabled()) {
          await edit.click();
          await expect(modal).toBeVisible();
        }
      }
    } finally {
      gate.resolve();
    }
    await expect(summary).toContainText("2026-01-02");
    if (!(await modal.isVisible())) await edit.click();
    const met = modal
      .locator(".ant-form-item")
      .filter({ has: page.locator("label").filter({ hasText: /^First met$/ }) })
      .last()
      .locator(".ant-space-compact .ant-select");
    await expect(met).toHaveText(["2026", "January", "2"]);
    await expect(modal).toHaveCSS("transform", "none");
    await expect(modal).toHaveCSS("opacity", "1");
    await met.last().scrollIntoViewIfNeeded();
    await page.screenshot({
      path: info.outputPath("first-meeting.png"),
      animations: "disabled",
    });
    await firstName.fill("Poppy");
    await save.click();
    await expect(modal).toBeHidden();
    const latest = await api(contact.path);
    expect(latest.first_name).toBe("Poppy");
    expect(Date.parse(latest.first_met_at)).toBe(Date.parse(instant));
  });
}

for (const entry of ["dates", "reminders", "profile"]) {
  test(
    "reopen after rejected calendar edit " + entry,
    async ({ page }, info) => {
      const { api, createContact, vault } = await setupEditor(page);
      const { path } = await createContact("Cedar", 1);
      const profile = entry === "profile";
      const reminder = entry === "reminders";
      const endpoint = profile
        ? path
        : path + "/" + entry + "/" + (await api(path + "/" + entry))[0].id;

      async function open(tab: Page, day: number, reopening = false) {
        const dialog = tab.locator(".ant-modal:visible");
        if (profile) {
          await tab
            .getByRole("button", { name: "edit Edit", exact: true })
            .first()
            .click();
        } else {
          // The rejected row is already mounted. Jumping to its section
          // again can move the edit button during the pointer gesture.
          if (!reopening) {
            await tab
              .getByRole("navigation", { name: "Contact sections" })
              .getByRole("button", {
                name: reminder ? "Notes and records" : "Profile and contact",
                exact: true,
              })
              .click();
          }
          const card = tab.locator(".ant-card").filter({
            has: tab.locator(".ant-card-head-title").filter({
              hasText: reminder ? /^Reminders$/ : /^Important Dates$/,
            }),
          });
          await card.getByRole("button", { name: "edit", exact: true }).click();
        }
        await expect(dialog).toHaveCSS("transform", "none");
        const picker = (
          profile
            ? dialog
                .locator(".ant-form-item")
                .filter({
                  has: tab.locator("label").filter({ hasText: /^Birthdate$/ }),
                })
                .last()
            : dialog
        ).locator(".ant-space-compact .ant-select");
        await expect(picker).toHaveText(["2025", "January", String(day)]);
        return { dialog, dayField: picker.nth(2) };
      }

      async function save(tab: Page, dialog: Locator) {
        const response = tab.waitForResponse(
          (r) => r.url().endsWith(endpoint) && r.request().method() === "PUT",
        );
        await submitCalendarEdit(dialog, profile);
        return response;
      }

      await page.goto(path);
      const first = await open(page, 1);
      await pickCalendarOption(page, first.dayField, /^2$/);
      const other = await page.context().newPage();
      await other.goto(path);
      const second = await open(other, 1);
      await pickCalendarOption(other, second.dayField, /^3$/);

      // Pause the PUT only after its submission number has been allocated.
      const sent = Promise.withResolvers<void>();
      const release = Promise.withResolvers<void>();
      await page.route("**/api" + endpoint, async (route) => {
        if (route.request().method() === "PUT") {
          sent.resolve();
          await release.promise;
        }
        await route.continue();
      });
      const rejected = save(page, first.dialog);
      await sent.promise;
      try {
        expect((await save(other, second.dialog)).status()).toBe(200);
        await expect(second.dialog).toBeHidden();
        expect(await other.pageErrors()).toEqual([]);
      } finally {
        release.resolve();
      }
      const conflict = await rejected;
      expect(conflict.status()).toBe(409);
      expect((await conflict.json()).error.code).toBe("CONFLICT");
      await expect(
        page.getByText(/This save is no longer valid/),
      ).toBeVisible();
      await expect(first.dialog.locator(".ant-btn-loading")).toHaveCount(0);

      // Exercise the old retry path if a rejected draft is still editable.
      const stale = await first.dayField.isVisible();
      async function reopen() {
        await expect(first.dialog).toBeHidden();
        const snapshot = path + "/" + (profile ? "edit-snapshot" : entry);
        const [response, editor] = await Promise.all([
          page.waitForResponse(
            (r) => r.request().method() === "GET" && r.url().endsWith(snapshot),
          ),
          open(page, 3, true),
        ]);
        expect(response.status()).toBe(200);
        return editor;
      }
      const { dialog } = stale ? first : await reopen();
      const name = profile
        ? dialog.locator("#first_name")
        : dialog.locator("input.ant-input").first();
      await name.fill("Spruce");
      const accepted = await save(page, dialog);
      expect(accepted.status()).toBe(200);
      await expect(dialog).toBeHidden();
      await page.reload();
      const dates = await api(path + "/dates");
      const reminders = await api(path + "/reminders");
      const pending = await api(vault + "/reminders");
      console.log(
        entry,
        "stale",
        stale,
        "saved days",
        dates[0].day,
        reminders[0].day,
        pending[0].day,
      );
      expect(dates).toMatchObject([{ day: reminder ? 1 : 3 }]);
      expect(reminders).toMatchObject([{ day: 3 }]);
      expect(pending).toMatchObject([{ day: 3 }]);
      expect(
        profile
          ? (await api(path)).first_name
          : (reminder ? reminders : dates)[0].label,
      ).toBe("Spruce");
      expect(stale).toBe(false);
      await open(page, 3);
      await page.screenshot({ path: info.outputPath("reopened-calendar.png") });
    },
  );
}

for (const delivered of [true, false]) {
  test(
    "cancel after a lost profile response, delivered=" + delivered,
    async ({ page }) => {
      const { createContact, api, open, modal, firstName, save, vault } =
        await setupEditor(page);
      const contact = await createContact("Juniper", 1);
      const { path } = contact;
      await page.goto(path);
      const dates = page.locator(".ant-card").filter({
        has: page
          .locator(".ant-card-head-title")
          .filter({ hasText: /^Important Dates$/ }),
      });
      const reminders = page.locator(".ant-card").filter({
        has: page
          .locator(".ant-card-head-title")
          .filter({ hasText: /^Reminders$/ }),
      });
      await expect(dates).toContainText("Jan 1, 2025");
      await page
        .getByRole("navigation", { name: "Contact sections" })
        .getByRole("button", { name: "Notes and records", exact: true })
        .click();
      await expect(reminders).toContainText("Jan 1, 2025");
      await open(contact);
      await expect(modal).toHaveCSS("transform", "none");
      await firstName.fill("Spruce");
      const day = modal
        .locator(".ant-form-item")
        .filter({
          has: page.locator("label").filter({ hasText: /^Birthdate$/ }),
        })
        .last()
        .locator(".ant-space-compact .ant-select")
        .nth(2);
      await selectJanuaryDay(page, day, 2);
      let writes = 0;
      let visits = 0;
      await page.route("**/api" + path, async (route) => {
        if (route.request().method() !== "PUT") {
          visits++;
          return route.continue();
        }
        writes++;
        if (delivered) expect((await route.fetch()).status()).toBe(200);
        await route.fulfill({
          status: 502,
          json: {
            success: false,
            error: { message: "Profile reply unavailable" },
          },
        });
      });
      await save.click();
      await expect(page.getByText("Profile reply unavailable")).toBeVisible();
      await expect(firstName).toHaveValue("Spruce");
      await modal.getByRole("button", { name: /cancel/i }).click();
      await expect(modal).toBeHidden();
      const expected = delivered ? 2 : 1;
      const name = delivered ? "Spruce" : "Juniper";
      await expect(
        page.getByRole("heading", { name: name + " Garden", exact: true }),
      ).toBeVisible();
      for (const card of [
        dates,
        reminders,
        page.getByTestId("contact-summary-card"),
      ])
        await expect(card).toContainText("Jan " + expected + ", 2025");
      expect(await api(path + "/dates")).toMatchObject([{ day: expected }]);
      expect(await api(path + "/reminders")).toMatchObject([{ day: expected }]);
      expect(await api(vault + "/reminders")).toMatchObject([
        { day: expected },
      ]);
      expect({ writes, visits }).toEqual({ writes: 1, visits: 0 });
    },
  );
}

for (const entry of ["profile", "profile superseded", "date"]) {
  test("correct a duplicate birthday in " + entry, async ({ page }) => {
    const { api, token, contacts, birthdate, firstName, save } =
      await setupEditor(page);
    const { id } = await api(contacts, { first_name: "Willow" });
    const path = contacts + "/" + id;
    await page.clock.setFixedTime(new Date("2025-04-10T12:00:00Z"));
    await page.goto(path);
    const profile = entry !== "date";
    const card = page
      .locator(".ant-card")
      .filter({ hasText: "Important Dates" });
    const dialog = page.locator(".ant-modal:visible");
    const type = dialog
      .locator(".ant-form-item")
      .filter({ hasText: "Date Type" })
      .locator(".ant-select");
    async function choose(name: string) {
      await type.click();
      const dropdown = page.locator(".ant-select-dropdown:visible");
      await expect(dropdown).toHaveCSS("transform", "none");
      await dropdown.getByText(name, { exact: true }).click();
      await expect(dropdown).toBeHidden();
    }
    const label = dialog.locator("input.ant-input").first();
    if (profile) {
      await page
        .getByRole("button", { name: "edit Edit", exact: true })
        .first()
        .click();
      await expect(dialog).toHaveCSS("transform", "none");
      await firstName.fill("Hazel");
      const picker = dialog
        .locator(".ant-form-item")
        .filter({
          has: page.locator("label").filter({ hasText: /^Birthdate$/ }),
        })
        .last()
        .locator(".ant-space-compact .ant-select");
      await pickCalendarOption(page, picker.nth(1), /^March$/);
      await pickCalendarOption(page, picker.nth(2), /^9$/);
    } else {
      await card.getByRole("button", { name: /add/i }).click();
      await expect(dialog).toHaveCSS("transform", "none");
      await choose("Birthdate");
      await label.fill("Family date");
    }
    const winning = await api(path + "/dates", {
      year: 2025,
      month: 1,
      day: 3,
      label: "Birthdate",
      date_precision: "full",
      calendar_type: "gregorian",
      remind_me: true,
      contact_important_date_type_id: birthdate.id,
    });
    async function submit() {
      const saved = page.waitForResponse(
        (r) =>
          r.url().endsWith(profile ? path : path + "/dates") &&
          r.request().method() === (profile ? "PUT" : "POST"),
      );
      await (
        profile ? save : dialog.locator(".ant-modal-footer .ant-btn-primary")
      ).click();
      return saved;
    }
    const refused = await submit();
    expect(refused.status()).toBe(409);
    await expect(
      page.getByText("This contact already has that profile date"),
    ).toBeVisible();
    await expect(dialog.locator(".ant-btn-loading")).toHaveCount(0);
    await expect(profile ? firstName : label).toHaveValue(
      profile ? "Hazel" : "Family date",
    );
    await expect(card).toContainText("Jan 3, 2025");
    expect((await refused.json()).error.details.reason).toBe(
      "IMPORTANT_DATE_SINGLETON",
    );
    expect((await api(path)).first_name).toBe("Willow");
    if (profile) {
      await dialog
        .getByRole("button", { name: "Delete", exact: true })
        .first()
        .click();
    } else {
      await choose("Deceased date");
      await label.fill("Family date");
    }
    const superseded = entry === "profile superseded";
    if (superseded) {
      const other = await page.request.put("/api" + path, {
        headers: { Authorization: "Bearer " + token },
        data: { first_name: "Maple", changed_fields: ["first_name"] },
      });
      expect(other.status()).toBe(200);
    }
    const corrected = await submit();
    expect(corrected.status()).toBe(superseded ? 409 : profile ? 200 : 201);
    await expect(dialog).toBeHidden();
    expect((await page.request.fetch(refused.request())).status()).toBe(409);
    expect((await api(path)).first_name).toBe(
      superseded ? "Maple" : profile ? "Hazel" : "Willow",
    );
    const dates = await api(path + "/dates");
    expect(dates).toHaveLength(profile ? 1 : 2);
    expect(dates).toContainEqual(
      expect.objectContaining({ id: winning.id, day: 3 }),
    );
    if (!profile)
      expect(dates).toContainEqual(
        expect.objectContaining({ label: "Family date" }),
      );
    console.log(
      entry,
      "duplicate 409, corrected",
      corrected.status(),
      "winner retained, stale replay 409",
    );
  });
}

for (const entry of ["profile", "dates", "reminders"]) {
  test(
    "fresh " + entry + " snapshot replaces a delayed linked list",
    async ({ page }) => {
      const { api, token, createContact, open } = await setupEditor(page);
      const contact = await createContact("Cedar", 1);
      const { path } = contact;
      const [date] = await api(path + "/dates");
      const fromReminder = entry === "reminders";
      const linked = path + (fromReminder ? "/dates" : "/reminders");
      const held = Promise.withResolvers<void>();
      const release = Promise.withResolvers<void>();
      const delivered = Promise.withResolvers<void>();
      await page.route(
        "**/api" + linked,
        async (route) => {
          const response = await route.fetch();
          expect((await response.json()).data).toMatchObject([{ day: 1 }]);
          held.resolve();
          await release.promise;
          await route.fulfill({ response });
          delivered.resolve();
        },
        { times: 1 },
      );
      const card = (title: RegExp) =>
        page.locator(".ant-card").filter({
          has: page.locator(".ant-card-head-title").filter({ hasText: title }),
        });
      const dates = card(/^Important Dates$/);
      const reminders = card(/^Reminders$/);
      try {
        await page.goto(path);
        const nav = page.getByRole("navigation", { name: "Contact sections" });
        await nav.getByRole("button", { name: "Notes and records" }).click();
        const editing = fromReminder ? reminders : dates;
        await expect(editing).toContainText("Jan 1, 2025");
        await held.promise;

        // Another client changes both rows after the initial GET was served.
        const response = await page.request.put(
          "/api" + path + "/dates/" + date.id,
          {
            headers: { Authorization: "Bearer " + token },
            data: { ...date, day: 2, changed_fields: ["date"] },
          },
        );
        expect(response.status()).toBe(200);
        expect(await api(linked)).toMatchObject([{ day: 2 }]);
        if (entry === "profile") {
          await open({ ...contact, day: 2 });
        } else {
          await editing.locator('[aria-label="edit"]').click();
          await expect(
            page.locator(".ant-modal:visible .ant-space-compact .ant-select"),
          ).toHaveText(["2025", "January", "2"]);
        }
        release.resolve();
        await delivered.promise;
        await page
          .locator(".ant-modal:visible")
          .getByRole("button", { name: /cancel/i })
          .click();
        await expect(dates).toContainText("Jan 2, 2025");
        await expect(reminders).toContainText("Jan 2, 2025");
      } finally {
        release.resolve();
      }
    },
  );
}

for (const entry of ["dates", "reminders"]) {
  test("refresh linked lists after rejected " + entry, async ({ page }) => {
    const { api, token, createContact } = await setupEditor(page);
    const { path } = await createContact("Dahlia", 1);
    const dates = page.locator(".ant-card").filter({
      has: page
        .locator(".ant-card-head-title")
        .filter({ hasText: /^Important Dates$/ }),
    });
    const reminders = page.locator(".ant-card").filter({
      has: page
        .locator(".ant-card-head-title")
        .filter({ hasText: /^Reminders$/ }),
    });
    const [date] = await api(path + "/dates");
    const [reminder] = await api(path + "/reminders");
    const editingDate = entry === "dates";
    const endpoint =
      path + "/" + entry + "/" + (editingDate ? date : reminder).id;
    await page.goto(path);
    await expect(dates).toContainText("Jan 1, 2025");
    const nav = page.getByRole("navigation", { name: "Contact sections" });
    await nav
      .getByRole("button", { name: "Notes and records", exact: true })
      .click();
    await expect(reminders).toContainText("Jan 1, 2025");
    if (editingDate)
      await nav
        .getByRole("button", { name: "Profile and contact", exact: true })
        .click();
    await (editingDate ? dates : reminders)
      .locator('[aria-label="edit"]')
      .click();
    const modal = page.locator(".ant-modal:visible");
    await expect(modal).toHaveCSS("transform", "none");
    await selectJanuaryDay(
      page,
      modal.locator(".ant-space-compact .ant-select").nth(2),
      2,
    );
    await page.route("**/api" + endpoint, async (route) => {
      if (route.request().method() === "PUT") {
        // The first editor has a reservation. A later edit of the other
        // resource commits under the same parent before this PUT reaches it.
        const response = await page.request.put(
          "/api" +
            path +
            (editingDate ? "/reminders/" + reminder.id : "/dates/" + date.id),
          {
            headers: { Authorization: "Bearer " + token },
            data: {
              ...(editingDate ? reminder : date),
              day: 3,
              changed_fields: ["date"],
            },
          },
        );
        expect(response.status()).toBe(200);
      }
      await route.continue();
    });
    const refused = page.waitForResponse(
      (r) => r.url().endsWith(endpoint) && r.request().method() === "PUT",
    );
    await modal.locator(".ant-modal-footer .ant-btn-primary").click();
    expect((await refused).status()).toBe(409);
    await expect(modal).toBeHidden();
    expect(await api(path + "/dates")).toMatchObject([
      { day: editingDate ? 1 : 3 },
    ]);
    expect(await api(path + "/reminders")).toMatchObject([{ day: 3 }]);
    await expect(dates).toContainText(
      editingDate ? "Jan 1, 2025" : "Jan 3, 2025",
    );
    await expect(reminders).toContainText("Jan 3, 2025");
    console.log(entry, "rejected 409, mounted days", editingDate ? 1 : 3, 3);
  });
}

test("keep the profile draft after a birthday was removed", async ({
  page,
}) => {
  const { api, token, createContact, open, firstName, yearly, save, modal } =
    await setupEditor(page);
  const contact = await createContact("Cedar", 1);
  const { path } = contact;
  const [date] = await api(path + "/dates");
  const card = page.locator(".ant-card").filter({
    has: page
      .locator(".ant-card-head-title")
      .filter({ hasText: /^Important Dates$/ }),
  });
  await page.goto(path);
  await expect(card).toContainText("Jan 1, 2025");
  await open(contact);
  await firstName.fill("Hazel");
  await yearly.click();
  const removed = await page.request.delete(
    "/api" + path + "/dates/" + date.id,
    {
      headers: { Authorization: "Bearer " + token },
    },
  );
  expect(removed.status()).toBe(204);
  async function submit() {
    const response = page.waitForResponse(
      (r) => r.url().endsWith(path) && r.request().method() === "PUT",
    );
    await save.click();
    return response;
  }
  expect((await submit()).status()).toBe(404);
  await expect(save).toBeEnabled();
  await expect(firstName).toHaveValue("Hazel");
  await expect(card).not.toContainText("Jan 1, 2025");
  expect((await api(path)).first_name).toBe("Cedar");
  // Undo the stale change and submit the retained name only.
  await yearly.click();
  expect((await submit()).status()).toBe(200);
  await expect(modal).toBeHidden();
  expect((await api(path)).first_name).toBe("Hazel");
  expect(await api(path + "/dates")).toEqual([]);
  expect(await api(path + "/reminders")).toEqual([]);
  console.log(
    "missing birthday 404, draft corrected 200, dates and reminders empty",
  );
});

for (const kind of ["date", "reminder"]) {
  test(
    "keep the first available " + kind + " draft across layout loading",
    async ({ page }) => {
      // Ensure the saved template and the temporary sections have different IDs.
      await setupEditor(page, false);
      const { createContact, api } = await setupEditor(page);
      const { path } = await createContact("Birch", 1);
      const layout = Promise.withResolvers<void>();
      await page.route("**/api" + path + "/tabs", async (route) => {
        const response = await route.fetch();
        expect(response.status()).toBe(200);
        await layout.promise;
        await route.fulfill({ response });
      });
      const date = kind === "date";
      const card = page.locator(".ant-card").filter({
        has: page.locator(".ant-card-head-title").filter({
          hasText: date ? /^Important Dates$/ : /^Reminders$/,
        }),
      });
      const add = card.getByRole("button", { name: /add/i });
      const edit = card.getByRole("button", { name: "edit", exact: true });
      const label = page.locator(".ant-modal:visible input.ant-input").first();
      async function beginDraft() {
        await add.click();
        await expect(page.locator(".ant-modal:visible")).toHaveCSS(
          "transform",
          "none",
        );
        await label.fill("Visit");
        await expect(label).toHaveValue("Visit");
      }
      await page.goto(path);
      const fallback = page.locator(
        date
          ? '[data-contact-section-key="2:contact"]'
          : '[data-contact-section-key="8:information"]',
      );
      try {
        await fallback.scrollIntoViewIfNeeded();
        await expect(card).toContainText("Jan 1, 2025");
        // Start as soon as the UI permits. A late layout must not discard
        // anything typed while the default section is still visible.
        const early = await add.isEnabled();
        if (early) await beginDraft();
        else await expect(edit).toBeDisabled();
        layout.resolve();
        await expect(fallback).toHaveCount(0);
        if (!early) {
          await page
            .getByRole("navigation", { name: "Contact sections" })
            .getByRole("button", {
              name: date ? "Profile and contact" : "Notes and records",
              exact: true,
            })
            .click();
          await expect(card).toContainText("Jan 1, 2025");
          await expect(edit).toBeEnabled();
          await beginDraft();
        }
        console.log(
          kind,
          "draft entered before layout",
          early,
          "visible after layout",
          await label.isVisible(),
        );
        await expect(label).toHaveValue("Visit");
        await page
          .locator(".ant-modal:visible")
          .getByRole("button", { name: "Cancel" })
          .click();
        await expect(label).toBeHidden();
        expect(await api(path + "/dates")).toMatchObject([{ day: 1 }]);
        expect(await api(path + "/reminders")).toMatchObject([{ day: 1 }]);
      } finally {
        layout.resolve();
      }
    },
  );
}

for (const [browser, timezone, year, day] of [
  ["America/Los_Angeles", "Asia/Tokyo", 2028, 1],
  ["Asia/Tokyo", "America/Los_Angeles", 2027, 31],
  ["Asia/Tokyo", "Asia/Tokyo", 2028, 1],
] as const) {
  test.describe(`reminder in ${timezone} from ${browser}`, () => {
    test.use({ timezoneId: browser });
    test("completes a reminder month on the viewer's New Year", async ({
      page,
    }, info) => {
      const { api, contacts, token } = await setupEditor(page);
      const preferences = "/api/settings/preferences";
      const prefs = await page.request.put(preferences, {
        headers: { Authorization: "Bearer " + token },
        data: { timezone, date_format: "YYYY-MM-DD" },
      });
      expect((await prefs.json()).data.timezone).toBe(timezone);
      const contact = await api(contacts, { first_name: "Orchid" });
      const path = contacts + "/" + contact.id;
      await api(path + "/reminders", {
        label: "Keep anniversary",
        type: "recurring_year",
        month: 12,
        day: 24,
      });
      await page.clock.setFixedTime(new Date("2027-12-31T16:00:00Z"));
      const gate = Promise.withResolvers<void>();
      const loading = page.waitForRequest(preferences);
      const loaded = page.waitForResponse(preferences);
      await page.route(preferences, async (route) => {
        await gate.promise;
        await route.continue();
      });
      const card = page.locator(".ant-card").filter({
        has: page
          .locator(".ant-card-head-title")
          .filter({ hasText: /^Reminders$/ }),
      });
      const add = card.getByRole("button", { name: /add/i });
      const edit = card.getByRole("button", { name: "edit", exact: true });
      try {
        await page.goto(path);
        await loading;
        await page
          .getByRole("button", { name: "Notes and records", exact: true })
          .click();
        await expect(edit).toBeVisible();
        expect.soft(await add.isEnabled()).toBe(false);
        expect.soft(await edit.isEnabled()).toBe(false);
      } finally {
        gate.resolve();
      }
      expect((await loaded).ok()).toBe(true);
      const modal = page.locator(".ant-modal:visible");
      const fields = modal.locator(".ant-space-compact .ant-select");
      await edit.click();
      await expect(fields).toHaveText(["December", "24"]);
      await modal.getByRole("button", { name: "Cancel" }).click();
      await expect(modal).toBeHidden();
      await add.click();
      await expect(modal).toHaveCSS("transform", "none");
      await modal.locator("input.ant-input").first().fill("Prepare visit");
      await expect(fields).toHaveCount(3);
      await pickCalendarOption(page, fields.nth(1), /^March$/);
      const selected = await fields.allTextContents();
      await modal.locator(".ant-select").last().click();
      const dropdown = page.locator(".ant-select-dropdown:visible");
      await expect(dropdown).toHaveCSS("transform", "none");
      await dropdown
        .locator(".ant-select-item-option")
        .filter({ hasText: /^One time$/ })
        .click();
      await expect(dropdown).toBeHidden();
      await modal.screenshot({ path: info.outputPath("reminder-month.png") });
      const endpoint = path + "/reminders";
      const saved = page.waitForResponse(
        (r) => r.url().endsWith(endpoint) && r.request().method() === "POST",
      );
      await modal.getByRole("button", { name: /ok/i }).click();
      const response = await saved;
      expect(response.status()).toBe(201);
      const rows = await api(endpoint);
      const row = rows.find(
        (r: { label: string }) => r.label === "Prepare visit",
      );
      console.log(
        timezone,
        browser,
        selected,
        "stored",
        row.year,
        row.month,
        row.day,
      );
      expect.soft(selected).toEqual([String(year), "March", String(day)]);
      const expected = { year, month: 3, day, type: "one_time" };
      expect.soft(response.request().postDataJSON()).toMatchObject(expected);
      expect(row).toMatchObject(expected);
      expect(rows).toHaveLength(2);
      await expect(modal).toBeHidden();
      await expect(card).toContainText("Prepare visit");
      await card
        .locator(".ant-list-item")
        .filter({ hasText: "Prepare visit" })
        .getByRole("button", { name: "edit", exact: true })
        .click();
      await expect(fields).toHaveText(selected);
    });
  });
}

test("reminder date actions recover in place after a preference error", async ({
  page,
}) => {
  const { api, contacts, token } = await setupEditor(page);
  const prefs = "/api/settings/preferences";
  const settings = await page.request.put(prefs, {
    headers: { Authorization: "Bearer " + token },
    data: { timezone: "Asia/Tokyo" },
  });
  expect((await settings.json()).data.timezone).toBe("Asia/Tokyo");
  const path =
    contacts + "/" + (await api(contacts, { first_name: "Cherry" })).id;
  const reminder = await api(path + "/reminders", {
    label: "Visit",
    type: "one_time",
    year: 2031,
    month: 5,
    day: 9,
  });
  await page.clock.setFixedTime(new Date("2027-12-31T16:00:00Z"));
  let unavailable = true;
  await page.route(prefs, (route) =>
    unavailable
      ? route.fulfill({
          status: 503,
          json: { success: false, error: { message: "Unavailable" } },
        })
      : route.continue(),
  );
  await page.goto(path);
  await page
    .getByRole("button", { name: "Notes and records", exact: true })
    .click();
  const card = page
    .locator(".ant-card")
    .filter({
      has: page
        .locator(".ant-card-head-title")
        .filter({ hasText: /^Reminders$/ }),
    });
  const add = card.getByRole("button", { name: /add/i });
  const edit = card.getByRole("button", { name: "edit", exact: true });
  const retry = page.getByRole("button", { name: /Reload.*Preferences/ });
  await expect(retry).toBeVisible();
  await expect(add).toBeDisabled();
  await expect(edit).toBeDisabled();
  unavailable = false;
  await retry.click();
  await expect(add).toBeEnabled();
  await edit.click();
  const modal = page.locator(".ant-modal:visible");
  const fields = modal.locator(".ant-space-compact .ant-select");
  await expect(fields).toHaveText(["2031", "May", "9"]);
  await pickCalendarOption(page, fields.nth(1), /^April$/);
  await expect(fields).toHaveText(["2031", "April", "9"]);
  const saved = page.waitForResponse(
    (r) =>
      r.url().endsWith(path + "/reminders/" + reminder.id) &&
      r.request().method() === "PUT",
  );
  await modal.getByRole("button", { name: /ok/i }).click();
  expect((await saved).status()).toBe(200);
  expect(await api(path + "/reminders")).toMatchObject([
    { id: reminder.id, year: 2031, month: 4, day: 9 },
  ]);
});

for (const [year, month, day, convertible] of [
  [1, 1, 10, false],
  [2026, 2, 17, true],
] as const) {
  test(`calendar switching keeps year ${year} saveable`, async ({
    page,
  }, info) => {
    const { api, contacts, token } = await setupEditor(page);
    const prefs = await page.request.put("/api/settings/preferences", {
      headers: { Authorization: "Bearer " + token },
      data: { timezone: "Asia/Tokyo", enable_alternative_calendar: true },
    });
    expect((await prefs.json()).data.enable_alternative_calendar).toBe(true);
    const path =
      contacts + "/" + (await api(contacts, { first_name: "Maple" })).id;
    const date = await api(path + "/dates", {
      label: "Festival",
      calendar_type: "gregorian",
      year,
      month,
      day,
      date_precision: "full",
    });
    await page.goto(path);
    await page
      .getByRole("button", { name: "Profile and contact", exact: true })
      .click();
    const card = page
      .locator(".ant-card")
      .filter({
        has: page
          .locator(".ant-card-head-title")
          .filter({ hasText: /^Important Dates$/ }),
      });
    await card.getByRole("button", { name: "edit", exact: true }).click();
    const modal = page.locator(".ant-modal:visible");
    const target = modal.getByText("Chinese Lunar", { exact: true });
    const fields = modal.locator(".ant-space-compact .ant-select");
    await expect(fields).toHaveText([
      String(year),
      convertible ? "February" : "January",
      String(day),
    ]);
    if (convertible) {
      await target.click();
      await expect(modal).toContainText("Gregorian: 2026-02-17");
    } else {
      await expect(target.locator("..").locator("input")).toBeDisabled();
      await expect(modal).not.toContainText("Chinese Lunar:");
      await expect(fields).toHaveText(["1", "January", "10"]);
    }
    await modal.locator("input.ant-input").first().fill("Festival day");
    await modal.screenshot({
      path: info.outputPath("calendar-year-" + year + ".png"),
    });
    const saved = page.waitForResponse(
      (r) =>
        r.url().endsWith(path + "/dates/" + date.id) &&
        r.request().method() === "PUT",
    );
    await modal.getByRole("button", { name: /ok/i }).click();
    expect((await saved).status()).toBe(200);
    const expected = convertible
      ? {
          calendar_type: "lunar",
          original_year: 2026,
          original_month: 1,
          original_day: 1,
        }
      : { calendar_type: "gregorian" };
    expect(await api(path + "/dates")).toMatchObject([
      { id: date.id, label: "Festival day", year, month, day, ...expected },
    ]);
  });
}

for (const concurrent of [true, false]) {
  test(
    "profile validation retry " +
      (concurrent ? "preserves concurrent name" : "saves corrected fields"),
    async ({ page }, testInfo) => {
      const { api, token, createContact, open, modal, firstName, save } =
        await setupEditor(page);
      const contact = await createContact("Willow", 1);
      await page.goto(contact.path);
      await open(contact);
      const middle = modal.locator("#middle_name");
      await firstName.fill("Hazel");
      await middle.fill("x".repeat(256));
      async function submit() {
        const reply = page.waitForResponse(
          (r) =>
            r.url().endsWith(contact.path) && r.request().method() === "PUT",
        );
        await save.click();
        return reply;
      }
      const refused = await submit();
      expect(refused.status()).toBe(422);
      expect((await refused.json()).error.code).toBe("VALIDATION_ERROR");
      await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
      await expect(firstName).toHaveValue("Hazel");
      expect((await api(contact.path)).first_name).toBe("Willow");
      if (concurrent) {
        const other = await page.request.put("/api" + contact.path, {
          headers: { Authorization: "Bearer " + token },
          data: { changed_fields: ["first_name"], first_name: "Maple" },
        });
        expect(other.status()).toBe(200);
      }
      await middle.fill("Branch");
      const corrected = await submit();
      const original = refused.request().postDataJSON().submission_id;
      const retry = corrected.request().postDataJSON();
      const stored = await api(contact.path);
      console.log(
        "profile validation 422, concurrent",
        concurrent,
        "retry",
        corrected.status(),
        "same reservation",
        retry.submission_id === original,
        "stored",
        stored.first_name,
        stored.middle_name,
      );
      expect(corrected.status()).toBe(concurrent ? 409 : 200);
      expect(original).toBeTruthy();
      expect(retry.submission_id).toBe(original);
      expect(retry.middle_name).toBe("Branch");
      await expect(modal).toBeHidden();
      expect(stored.first_name).toBe(concurrent ? "Maple" : "Hazel");
      expect(stored.middle_name ?? "").toBe(concurrent ? "" : "Branch");
      expect(await api(contact.path + "/dates")).toHaveLength(1);
      await open({ ...contact, name: concurrent ? "Maple" : "Hazel" });
      await expect(middle).toHaveValue(concurrent ? "" : "Branch");
      await page.screenshot({
        path: testInfo.outputPath("after-validation-retry.png"),
      });
    },
  );
}

test("birthday save preserves independent label changes after cache eviction", async ({
  page,
}, info) => {
  const { api, vault, createContact, modal, open, save, token } =
    await setupEditor(page);
  const contact = await createContact("Cedar", 1);
  const { path } = contact;
  const removed = await api(vault + "/settings/labels", { name: "Former" });
  const added = await api(vault + "/settings/labels", { name: "Newcomer" });
  const original = await api(path + "/labels", { label_id: removed.id });
  await page.route("**/api" + path + "/tabs", async (route) => {
    const response = await route.fetch();
    const json = await response.json();
    for (const tab of json.data.pages) {
      tab.modules = tab.modules?.filter(
        (module: { type: string }) =>
          module.type !== "labels" && module.type !== "contact_summary",
      );
    }
    await route.fulfill({ response, json });
  });
  await page.clock.install({ time: new Date("2025-01-03T12:00:00Z") });
  await page.goto(path);
  await open(contact);
  await expect(modal).toContainText("Former");
  await expect(modal).toHaveCSS("transform", "none");
  await expect(page.getByTestId("contact-summary-card")).toHaveCount(0);
  await page.clock.fastForward(301_000);
  const deleted = await page.request.delete(
    "/api" + path + "/labels/" + original.id,
    {
      headers: { Authorization: "Bearer " + token },
    },
  );
  expect(deleted.ok()).toBe(true);
  const other = await api(path + "/labels", { label_id: added.id });
  const writes: string[] = [];
  page.on("request", (request) => {
    if (request.url().includes(path + "/labels") && request.method() !== "GET")
      writes.push(request.method());
  });
  const day = modal
    .locator(".ant-form-item")
    .filter({ has: page.locator("label").filter({ hasText: /^Birthdate$/ }) })
    .last()
    .locator(".ant-space-compact .ant-select")
    .nth(2);
  await selectJanuaryDay(page, day, 2);
  await save.click();
  await expect(modal).toBeHidden();
  expect(await api(path + "/dates")).toMatchObject([{ day: 2 }]);
  expect(await api(path + "/reminders")).toMatchObject([{ day: 2 }]);
  expect.soft(writes).toEqual([]);
  expect(await api(path + "/labels")).toMatchObject([
    { id: other.id, label_id: added.id },
  ]);
  await page.reload();
  await open({ ...contact, day: 2 });
  await expect(modal).toContainText("Newcomer");
  await expect(modal).not.toContainText("Former");
  await page.screenshot({
    path: info.outputPath("birthday-with-independent-label.png"),
    animations: "disabled",
  });
});

for (const lost of [false, true]) {
  test(
    "label retry respects later edits, lost receipt=" + lost,
    async ({ page }) => {
      const { api, vault, createContact, modal, open, save, firstName, token } =
        await setupEditor(page);
      const contact = await createContact("Clover", 1);
      const { path } = contact;
      const saved = await api(vault + "/settings/labels", { name: "Meadow" });
      const retry = await api(vault + "/settings/labels", { name: "Forest" });
      const independent = await api(vault + "/settings/labels", {
        name: "Lake",
      });
      await page.goto(path);
      await open(contact);
      await expect(modal).toHaveCSS("transform", "none");
      const labels = modal
        .locator(".ant-select")
        .filter({ has: page.locator("#label_ids") });
      const choose = async (names: string[]) => {
        await labels.click();
        const menu = page.locator(".ant-select-dropdown:visible");
        await expect(menu).toHaveCSS("transform", "none");
        for (const name of names) {
          await menu
            .locator(".ant-select-item-option")
            .filter({ hasText: name })
            .click();
        }
        await firstName.click();
      };
      await choose(["Meadow", "Forest"]);
      await expect(labels).toContainText("Meadow");
      await expect(labels).toContainText("Forest");
      const posts: number[] = [];
      const deletes: string[] = [];
      let profiles = 0;
      page.on("request", (r) => {
        if (r.method() === "PUT" && r.url().endsWith(path)) profiles++;
        if (r.method() === "DELETE" && r.url().includes(path + "/labels/"))
          deletes.push(new URL(r.url()).pathname.split("/").pop()!);
      });
      await page.route("**/api" + path + "/labels", async (route) => {
        if (route.request().method() !== "POST") return route.continue();
        const id = route.request().postDataJSON().label_id;
        const first = !posts.includes(id);
        posts.push(id);
        if (!first || (id === saved.id && !lost)) return route.continue();
        if (id === saved.id) expect((await route.fetch()).ok()).toBe(true);
        return route.fulfill({
          status: 503,
          json: { success: false, error: { message: "Label unavailable" } },
        });
      });
      await save.click();
      await expect.poll(() => posts.length).toBe(2);
      await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
      const rows = await api(path + "/labels");
      expect(rows).toMatchObject([{ label_id: saved.id }]);
      if (lost) {
        await choose(["Meadow"]);
        await expect(labels).not.toContainText("Meadow");
      } else {
        const removed = await page.request.delete(
          "/api" + path + "/labels/" + rows[0].id,
          {
            headers: { Authorization: "Bearer " + token },
          },
        );
        expect(removed.ok()).toBe(true);
      }
      const added = await api(path + "/labels", { label_id: independent.id });
      await save.click();
      await expect(modal).toBeHidden();
      expect(profiles).toBe(1);
      expect(posts.filter((id) => id === saved.id)).toHaveLength(1);
      expect(posts.filter((id) => id === retry.id)).toHaveLength(2);
      expect(deletes).toEqual(lost ? [String(rows[0].id)] : []);
      const final = await api(path + "/labels");
      expect(final).toHaveLength(2);
      expect(final).toContainEqual(
        expect.objectContaining({ id: added.id, label_id: independent.id }),
      );
      expect(final).toContainEqual(
        expect.objectContaining({ label_id: retry.id }),
      );
    },
  );
}

test("removing a label preserves a concurrently replaced assignment", async ({
  page,
}) => {
  const { api, vault, createContact, modal, open, save, firstName, token } =
    await setupEditor(page);
  const contact = await createContact("Heather", 1);
  const { path } = contact;
  const original = await api(vault + "/settings/labels", { name: "Spring" });
  const next = await api(vault + "/settings/labels", { name: "Winter" });
  const row = await api(path + "/labels", { label_id: original.id });
  await page.goto(path);
  await open(contact);
  await expect(modal).toHaveCSS("transform", "none");
  const labels = modal
    .locator(".ant-select")
    .filter({ has: page.locator("#label_ids") });
  await expect(labels).toContainText("Spring");
  await labels.click();
  const menu = page.locator(".ant-select-dropdown:visible");
  await expect(menu).toHaveCSS("transform", "none");
  await menu
    .locator(".ant-select-item-option")
    .filter({ hasText: "Spring" })
    .click();
  await firstName.click();
  await expect(menu).toHaveCount(0);
  await expect(labels).not.toContainText("Spring");
  const assignment = "/api" + path + "/labels/" + row.id;
  let removals = 0;
  await page.route("**" + assignment + "*", async (route) => {
    expect(route.request().method()).toBe("DELETE");
    removals++;
    const replaced = await page.request.put(assignment, {
      headers: { Authorization: "Bearer " + token },
      data: { label_id: next.id },
    });
    expect(replaced.status()).toBe(200);
    expect((await replaced.json()).data).toMatchObject({
      id: row.id,
      label_id: next.id,
    });
    return route.continue();
  });
  const day = modal
    .locator(".ant-form-item")
    .filter({ has: page.locator("label").filter({ hasText: /^Birthdate$/ }) })
    .last()
    .locator(".ant-space-compact .ant-select")
    .nth(2);
  await selectJanuaryDay(page, day, 2);
  await save.click();
  await expect(modal).toBeHidden();
  expect(removals).toBe(1);
  expect(await api(path + "/dates")).toMatchObject([{ day: 2 }]);
  expect(await api(path + "/reminders")).toMatchObject([{ day: 2 }]);
  expect(await api(path + "/labels")).toMatchObject([
    { id: row.id, label_id: next.id },
  ]);
  await page.reload();
  await open({ ...contact, day: 2 });
  await expect(modal).toContainText("Winter");
  await expect(modal).not.toContainText("Spring");
});

test("reports preserve a Gregorian month without a day or year", async ({
  page,
}, info) => {
  const { api, vault, createContact } = await setupEditor(page);
  const { path } = await createContact("Spring", 1);
  const date = await api(path + "/dates", { label: "Orchard", month: 6 });
  expect(date.month).toBe(6);
  await page.goto(vault + "/reports");
  const row = page.getByRole("row", { name: /Orchard/ });
  await expect(row).toBeVisible();
  await row.scrollIntoViewIfNeeded();
  await page.screenshot({
    path: info.outputPath("month-only-report.png"),
    animations: "disabled",
  });
  await expect(row.getByText("06", { exact: true })).toBeVisible();
});

for (const method of ["POST", "DELETE"]) {
  test(
    "late label " + method + " cannot reverse a confirmed choice",
    async ({ page }, info) => {
      const { api, vault, createContact, modal, open, save, firstName, token } =
        await setupEditor(page);
      const contact = await createContact("Fern", 1);
      const endpoint = contact.path + "/labels";
      const label = await api(vault + "/settings/labels", { name: "Canopy" });
      const independent = await api(vault + "/settings/labels", {
        name: "Grove",
      });
      const assigned =
        method === "DELETE"
          ? await api(endpoint, { label_id: label.id })
          : undefined;
      await page.goto(contact.path);
      await open(contact);
      const labels = modal
        .locator(".ant-select")
        .filter({ has: page.locator("#label_ids") });
      const toggle = async () => {
        await labels.click();
        const menu = page.locator(".ant-select-dropdown:visible");
        await expect(menu).toHaveCSS("transform", "none");
        await menu
          .locator(".ant-select-item-option")
          .filter({ hasText: "Canopy" })
          .click();
        await firstName.click();
      };
      await expect(modal).toHaveCSS("transform", "none");
      await toggle();
      // The network lost the response while the original request was still queued.
      let pending: (() => Promise<number>) | undefined;
      let profiles = 0;
      page.on("request", (r) => {
        if (r.method() === "PUT" && r.url().endsWith(contact.path)) profiles++;
      });
      await page.route("**/api" + endpoint + "**", async (route) => {
        const request = route.request();
        if (request.method() !== method || pending) return route.continue();
        const key = request.headers()["idempotency-key"];
        const data = request.postDataBuffer() ?? undefined;
        pending = async () =>
          (
            await page.request.fetch(request.url(), {
              method,
              data,
              headers: {
                Authorization: "Bearer " + token,
                "Content-Type": "application/json",
                ...(key ? { "Idempotency-Key": key } : {}),
              },
            })
          ).status();
        await route.fulfill({
          status: 503,
          json: { success: false, error: { message: "Response unavailable" } },
        });
      });
      await save.click();
      await expect.poll(() => !!pending).toBe(true);
      await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
      await toggle();
      const added = await api(endpoint, { label_id: independent.id });
      await save.click();
      await expect(modal).toBeHidden();
      const status = await pending!();
      const rows = await api(endpoint);
      expect(rows).toHaveLength(assigned ? 2 : 1);
      for (const expected of assigned ? [assigned, added] : [added]) {
        expect(rows).toContainEqual(
          expect.objectContaining({
            id: expected.id,
            label_id: expected.label_id,
          }),
        );
      }
      expect(status).toBe(409);
      expect(profiles).toBe(1);
      await page.reload();
      await open(contact);
      await expect(labels).toContainText("Grove");
      if (assigned) await expect(labels).toContainText("Canopy");
      else await expect(labels).not.toContainText("Canopy");
      await page.screenshot({
        path: info.outputPath("delayed-label-" + method.toLowerCase() + ".png"),
        animations: "disabled",
      });
    },
  );
}

test("lost profile conflict cannot revive the stale birthday", async ({
  page,
}) => {
  const { api, createContact, open, firstName, modal, token, save } =
    await setupEditor(page);
  const contact = await createContact("Willow", 1);
  const dates = contact.path + "/dates";
  const [birthday] = await api(dates);
  await page.goto(contact.path);
  await open(contact);
  const day = modal
    .locator(".ant-form-item")
    .filter({ has: page.locator("label").filter({ hasText: /^Birthdate$/ }) })
    .last()
    .locator(".ant-space-compact .ant-select")
    .nth(2);
  await selectJanuaryDay(page, day, 2);
  await page.route(
    "**/api" + contact.path,
    async (route) => {
      const other = await page.request.put("/api" + dates + "/" + birthday.id, {
        headers: { Authorization: "Bearer " + token },
        data: { ...birthday, day: 3, changed_fields: ["date"] },
      });
      expect(other.status()).toBe(200);
      const refused = await route.fetch();
      expect(refused.status()).toBe(409);
      await route.fulfill({
        status: 503,
        json: { success: false, error: { message: "Lost reply" } },
      });
    },
    { times: 1 },
  );
  const submit = async () => {
    const reply = page.waitForResponse(
      (r) => r.url().endsWith(contact.path) && r.request().method() === "PUT",
    );
    await save.click();
    return reply;
  };
  expect((await submit()).status()).toBe(503);
  await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
  await firstName.fill("Fern");
  const retry = await submit();
  const stored = await api(dates);
  console.log(
    "lost conflict retry",
    retry.status(),
    "stored day",
    stored[0].day,
  );
  expect(retry.status()).toBe(409);
  await expect(modal).toBeHidden();
  expect(stored).toMatchObject([{ id: birthday.id, day: 3 }]);
  expect(await api(contact.path + "/reminders")).toMatchObject([{ day: 3 }]);
  await open({ ...contact, day: 3 });
});

for (const mixed of [false, true]) {
  test(
    "explicit label conflict ends the draft" +
      (mixed ? " with another failed change" : ""),
    async ({ page }, info) => {
      const { api, vault, createContact, open, firstName, modal, token, save } =
        await setupEditor(page);
      const contact = await createContact("Willow", 1);
      const endpoint = contact.path + "/labels";
      const alternate = await api(vault + "/settings/labels", {
        name: "Autumn",
      });
      const label = await api(vault + "/settings/labels", { name: "Spring" });
      if (mixed) await api(endpoint, { label_id: alternate.id });
      const row = await api(endpoint, { label_id: label.id });
      await page.goto(contact.path);
      await open(contact);
      const labels = modal
        .locator(".ant-select")
        .filter({ has: page.locator("#label_ids") });
      const toggle = async (name: string) => {
        await expect(modal).toHaveCSS("transform", "none");
        await labels.click();
        const menu = page.locator(".ant-select-dropdown:visible");
        await expect(menu).toHaveCSS("transform", "none");
        await menu
          .locator(".ant-select-item-option")
          .filter({ hasText: name })
          .click();
        await firstName.click();
        await expect(menu).toHaveCount(0);
        await expect(labels).not.toContainText(name);
      };
      if (mixed) await toggle("Autumn");
      await toggle("Spring");
      let deletes = 0;
      const assignment = "/api" + endpoint + "/" + row.id;
      await page.route("**/api" + endpoint + "/**", async (route) => {
        if (route.request().method() !== "DELETE") return route.continue();
        deletes++;
        if (!route.request().url().includes(assignment)) {
          return route.fulfill({
            status: 503,
            json: { success: false, error: { message: "Lost reply" } },
          });
        }
        if (deletes <= (mixed ? 2 : 1)) {
          // Another editor explicitly reconfirms the same assignment after reservation.
          const confirmed = await page.request.put(assignment, {
            headers: { Authorization: "Bearer " + token },
            data: { label_id: label.id },
          });
          expect(confirmed.status()).toBe(200);
        }
        return route.continue();
      });
      const refusal = page.waitForResponse(
        (r) =>
          r.url().includes(assignment) && r.request().method() === "DELETE",
      );
      await save.click();
      expect((await refusal).status()).toBe(409);
      await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
      await expect.soft(modal).toBeHidden();
      if (!(await modal.isVisible())) await open(contact);
      await firstName.fill("Fern");
      await save.click();
      await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
      const stored = await api(endpoint);
      console.log(
        "label conflict, deletes",
        deletes,
        "remaining",
        stored.length,
      );
      expect(stored).toContainEqual(
        expect.objectContaining({ id: row.id, label_id: label.id }),
      );
      expect(deletes).toBe(mixed ? 2 : 1);
      await expect(modal).toBeHidden();
      await open({ ...contact, name: "Fern" });
      await expect(labels).toContainText("Spring");
      await expect(modal).toHaveCSS("transform", "none");
      await page.screenshot({
        path: info.outputPath("reconfirmed-label.png"),
        animations: "disabled",
      });
      await toggle("Spring");
      await save.click();
      await expect(modal).toBeHidden();
      expect(deletes).toBe(mixed ? 3 : 2);
      expect(await api(endpoint)).toHaveLength(mixed ? 1 : 0);
    },
  );
}

for (const item of ["dates", "reminders"]) {
  test("lost calendar conflict preserves the newer " + item, async ({ page }) => {
    const { endpoint, rem, dialog, fields, reopen, submit, state, token } =
      await standaloneEditor(page, item);
    expect(await reopen()).toBe("1");
    await pickCalendarOption(page, fields.nth(2), /^2$/);
    await page.route(
      "**/api" + endpoint,
      async (route) => {
        const other = await page.request.put("/api" + endpoint, {
          headers: { Authorization: "Bearer " + token },
          data: {
            ...route.request().postDataJSON(),
            submission_id: undefined,
            day: 3,
          },
        });
        expect(other.status()).toBe(200);
        expect((await route.fetch()).status()).toBe(409);
        await route.fulfill({
          status: 503,
          json: { success: false, error: { message: "Lost reply" } },
        });
      },
      { times: 1 },
    );
    expect(await submit()).toBe(503);
    await expect(dialog.locator(".ant-btn-loading")).toHaveCount(0);
    const before = await state();
    expect(before).toEqual(januaryEditorState(rem, 3));
    await dialog.locator("input.ant-input").first().fill("Revised");
    const status = await submit();
    const after = await state();
    console.log(item, "lost conflict retry", status, after);
    expect(status).toBe(409);
    await expect(dialog).toBeHidden();
    expect(after).toEqual(januaryEditorState(rem, 3));
    expect(await reopen()).toBe("3");
  });
}

test("label recovery keeps its order across a failed assignment read", async ({
  page,
}) => {
  const { api, vault, createContact, open, firstName, modal, token, save } =
    await setupEditor(page);
  const contact = await createContact("Willow", 1);
  const endpoint = contact.path + "/labels";
  const label = await api(vault + "/settings/labels", { name: "Spring" });
  const row = await api(endpoint, { label_id: label.id });
  const assignment = "/api" + endpoint + "/" + row.id;
  await page.goto(contact.path);
  await open(contact);
  await expect(modal).toHaveCSS("transform", "none");
  await modal
    .locator(".ant-select")
    .filter({ has: page.locator("#label_ids") })
    .click();
  const menu = page.locator(".ant-select-dropdown:visible");
  await expect(menu).toHaveCSS("transform", "none");
  await menu
    .locator(".ant-select-item-option")
    .filter({ hasText: "Spring" })
    .click();
  await firstName.click();
  const lost = {
    status: 503,
    json: { success: false, error: { message: "Lost reply" } },
  };
  await page.route(
    "**" + assignment + "*",
    async (route) => {
      const other = await page.request.put(assignment, {
        headers: { Authorization: "Bearer " + token },
        data: { label_id: label.id },
      });
      expect(other.status()).toBe(200);
      expect((await route.fetch()).status()).toBe(409);
      await route.fulfill(lost);
    },
    { times: 1 },
  );
  const submit = async (path: string, method: string) => {
    const response = page.waitForResponse(
      (r) => r.url().includes(path) && r.request().method() === method,
    );
    await save.click();
    const status = (await response).status();
    await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
    return status;
  };
  expect(await submit(assignment, "DELETE")).toBe(503);
  await page.route("**/api" + endpoint, (route) => route.fulfill(lost), {
    times: 1,
  });
  expect(await submit(endpoint, "GET")).toBe(503);
  const status = await submit(assignment, "DELETE");
  const current = await api(endpoint);
  console.log("label after failed read", status, "remaining", current.length);
  expect(status).toBe(409);
  await expect(modal).toBeHidden();
  expect(current).toMatchObject([{ id: row.id, label_id: label.id }]);
});

for (const phase of ["opening", "recovery", "before click"] as const) {
  test(`favorite intent after another window changes it during ${phase}`, async ({
    page,
  }, info) => {
    const { token, api, createContact, open, firstName, save, modal } =
      await setupEditor(page);
    const contact = await createContact("Willow", 1);
    const endpoint = "/api" + contact.path;
    const favorite = endpoint + "/favorite";
    const button = page.getByRole("button", { name: /star (un)?favorite/i });
    await page.goto(contact.path);
    await expect(button).toHaveText("Favorite");
    await page.waitForLoadState("networkidle");
    let visits = 0;
    let writes = 0;
    page.on("request", (request) => {
      const path = new URL(request.url()).pathname;
      if (path === endpoint && request.method() === "GET") visits++;
      if (path === favorite && request.method() === "PUT") writes++;
    });
    if (phase === "recovery") await open(contact);
    const other = await page.request.put(favorite, {
      headers: { Authorization: "Bearer " + token },
    });
    expect((await other.json()).data.is_favorite).toBe(true);
    if (phase === "opening") {
      const arrived = Promise.withResolvers<void>();
      const release = Promise.withResolvers<void>();
      await page.route(
        "**" + endpoint,
        async (route) => {
          const response = await route.fetch();
          expect((await response.json()).data.is_favorite).toBe(true);
          arrived.resolve();
          await release.promise;
          await route.fulfill({ response });
        },
        { times: 1 },
      );
      await page.evaluate(() => {
        window.dispatchEvent(new Event("offline"));
        window.dispatchEvent(new Event("online"));
      });
      await arrived.promise;
      try {
        await open(contact);
      } finally {
        release.resolve();
      }
    } else if (phase === "recovery") {
      await page.route(
        "**" + endpoint,
        (route) => route.fulfill({ status: 503, json: { success: false } }),
        { times: 1 },
      );
      const recovery = page.waitForResponse((r) =>
        r.url().endsWith(endpoint + "/edit-snapshot"),
      );
      await firstName.fill("Draft");
      await save.click();
      expect((await (await recovery).json()).data.is_favorite).toBe(true);
      await expect(modal.locator(".ant-btn-loading")).toHaveCount(0);
      await expect(firstName).toHaveValue("Draft");
    }
    if (phase !== "before click") {
      await modal.getByRole("button", { name: /cancel/i }).click();
      await expect(modal).toBeHidden();
    }
    await page.waitForLoadState("networkidle");
    expect(visits).toBe(phase === "opening" ? 1 : 0);
    const visible = await button.innerText();
    expect
      .soft(visible)
      .toBe(phase === "before click" ? "Favorite" : "Unfavorite");
    await page.screenshot({
      path: info.outputPath("favorite-intent.png"),
      animations: "disabled",
    });
    const receipt = page.waitForResponse(
      (r) => new URL(r.url()).pathname === favorite,
    );
    await button.click();
    const confirmed = (await (await receipt).json()).data.is_favorite;
    const stored = (await api(contact.path + "/edit-snapshot")).is_favorite;
    console.log({ phase, visible, confirmed, stored, writes });
    expect(writes).toBe(1);
    expect(confirmed).toBe(visible === "Favorite");
    expect(stored).toBe(confirmed);
    await expect(button).toHaveText(stored ? "Unfavorite" : "Favorite");
  });
}

test("favorite receipt survives an older edit snapshot", async ({ page }) => {
  const { createContact, modal, api, firstName } = await setupEditor(page);
  const { path } = await createContact("Linden", 1);
  await page.goto(path);
  const edit = page
    .getByRole("button", { name: "edit Edit", exact: true })
    .first();
  await expect(edit).toBeVisible();
  await page.waitForLoadState("networkidle");
  const hold = await delayCalendarList(
    page,
    "**/api" + path + "/edit-snapshot",
  );
  await edit.click();
  await hold.arrived.promise;
  const refreshed = page.waitForResponse((r) =>
    r.url().endsWith("/api" + path),
  );
  try {
    await page.getByRole("button", { name: /star Favorite/i }).click();
    await expect(
      page.getByRole("button", { name: /Unfavorite/i }),
    ).toBeVisible();
    await (await refreshed).finished();
  } finally {
    hold.release.resolve();
  }
  await hold.done.promise;
  await expect(firstName).toHaveValue("Linden");
  await modal.getByRole("button", { name: /cancel/i }).click();
  await expect(modal).toBeHidden();
  await expect(page.getByRole("button", { name: /Unfavorite/i })).toBeVisible();
  expect((await api(path + "/edit-snapshot")).is_favorite).toBe(true);
});

test("older background detail completes before the new favorite snapshot", async ({
  page,
}) => {
  const { token, createContact, modal, firstName } = await setupEditor(page);
  const { path } = await createContact("Hazel", 1);
  const endpoint = "/api" + path;
  await page.goto(path);
  const button = page.getByRole("button", { name: /star (un)?favorite/i });
  await expect(button).toHaveText("Favorite");
  await page.waitForLoadState("networkidle");
  const pending = Promise.withResolvers<void>();
  const release = Promise.withResolvers<void>();
  const snapshot = Promise.withResolvers<void>();
  const publish = Promise.withResolvers<void>();
  const refreshed = page.waitForResponse((r) => r.url().endsWith(endpoint));
  let delayed = false;
  await page.route(
    (url) =>
      url.pathname === endpoint || url.pathname === endpoint + "/edit-snapshot",
    async (route) => {
      const response = await route.fetch();
      const favorite = (await response.json()).data.is_favorite;
      if (route.request().url().endsWith(endpoint)) {
        expect(favorite).toBe(false);
        pending.resolve();
        await release.promise;
      } else if (!delayed) {
        delayed = true;
        expect(favorite).toBe(true);
        snapshot.resolve();
        await publish.promise;
      }
      await route.fulfill({ response });
    },
  );
  await page.evaluate(() => {
    window.dispatchEvent(new Event("offline"));
    window.dispatchEvent(new Event("online"));
  });
  await pending.promise;
  const write = await page.request.put(endpoint + "/favorite", {
    headers: { Authorization: "Bearer " + token },
  });
  expect((await write.json()).data.is_favorite).toBe(true);
  await page
    .getByRole("button", { name: "edit Edit", exact: true })
    .first()
    .click();
  await snapshot.promise;
  release.resolve();
  await (await refreshed).finished();
  publish.resolve();
  await expect(firstName).toHaveValue("Hazel");
  await modal.getByRole("button", { name: /cancel/i }).click();
  await expect(button).toHaveText("Unfavorite");
});

test("lost favorite receipt recovers the committed choice without replay", async ({
  page,
}) => {
  const { api, createContact } = await setupEditor(page);
  const { path } = await createContact("Aspen", 1);
  await page.goto(path);
  const button = page.getByRole("button", { name: /star (un)?favorite/i });
  await expect(button).toHaveText("Favorite");
  await page.waitForLoadState("networkidle");
  let writes = 0;
  let visits = 0;
  page.on("request", (r) => {
    const key = new URL(r.url()).pathname;
    if (key === "/api" + path + "/favorite" && r.method() === "PUT") writes++;
    if (key === "/api" + path && r.method() === "GET") visits++;
  });
  await page.route(
    "**/favorite*",
    async (route) => {
      const saved = await route.fetch();
      expect((await saved.json()).data.is_favorite).toBe(true);
      await route.fulfill({ status: 503, json: { success: false } });
    },
    { times: 1 },
  );
  await button.click();
  await expect(button).toHaveText("Unfavorite");
  expect((await api(path + "/edit-snapshot")).is_favorite).toBe(true);
  expect({ visits, writes }).toEqual({ visits: 0, writes: 1 });
});

test("a newer detail refresh survives an older favorite snapshot", async ({
  page,
}) => {
  const { token, createContact, modal, firstName } = await setupEditor(page);
  const { path } = await createContact("Ash", 1);
  const endpoint = "/api" + path;
  await page.goto(path);
  const button = page.getByRole("button", { name: /star (un)?favorite/i });
  await expect(button).toHaveText("Favorite");
  await page.waitForLoadState("networkidle");
  const arrived = Promise.withResolvers<void>();
  const publish = Promise.withResolvers<void>();
  const pending = Promise.withResolvers<void>();
  const release = Promise.withResolvers<void>();
  await page.route(
    (url) =>
      url.pathname === endpoint || url.pathname === endpoint + "/edit-snapshot",
    async (route) => {
      const response = await route.fetch();
      const detail = route.request().url().endsWith(endpoint);
      expect((await response.json()).data.is_favorite).toBe(detail);
      if (detail) {
        pending.resolve();
        await release.promise;
      } else {
        arrived.resolve();
        await publish.promise;
      }
      await route.fulfill({ response });
    },
  );
  await page
    .getByRole("button", { name: "edit Edit", exact: true })
    .first()
    .click();
  await arrived.promise;
  const write = await page.request.put(endpoint + "/favorite", {
    headers: { Authorization: "Bearer " + token },
  });
  expect((await write.json()).data.is_favorite).toBe(true);
  await page.evaluate(() => {
    window.dispatchEvent(new Event("offline"));
    window.dispatchEvent(new Event("online"));
  });
  await pending.promise;
  publish.resolve();
  try {
    await expect(firstName).toHaveValue("Ash");
  } finally {
    release.resolve();
  }
  await modal.getByRole("button", { name: /cancel/i }).click();
  await expect(button).toHaveText("Unfavorite");
});

for (const target of [true, false]) {
  test(`viewer recovers favorite=${target} after a lost receipt`, async ({
    page,
  }) => {
    const { api, vault, createContact, contacts } = await setupEditor(
      page,
      false,
    );
    const { path, id } = await createContact("Sage", 1);
    const email = `viewer-${crypto.randomUUID()}@example.test`;
    const invitation = await api(vault + "/settings/invitations", {
      email,
      permission: 300,
    });
    const password = crypto.randomUUID();
    const accepted = await page.request.post("/api/invitations/accept", {
      data: {
        first_name: "Viewer",
        password,
        token: new URL(invitation.invite_link).searchParams.get("token"),
      },
    });
    expect(accepted.ok()).toBe(true);
    const login = await page.request.post("/api/auth/login", {
      data: { email, password },
    });
    expect(login.ok()).toBe(true);
    const { token } = (await login.json()).data;
    const headers = { Authorization: "Bearer " + token };
    const endpoint = "/api" + path;
    const forbidden = await page.request.get(endpoint + "/edit-snapshot", {
      headers,
    });
    expect(forbidden.status()).toBe(403);
    if (!target) {
      const seeded = await page.request.put(endpoint + "/favorite", {
        headers,
      });
      expect((await seeded.json()).data.is_favorite).toBe(true);
    }
    await page.addInitScript(
      (value) => localStorage.setItem("token", value),
      token,
    );
    await page.goto(path);
    const button = page.getByRole("button", { name: /star (un)?favorite/i });
    await expect(button).toHaveText(target ? "Favorite" : "Unfavorite");
    await page.waitForLoadState("networkidle");
    let writes = 0;
    let visits = 0;
    let snapshots = 0;
    page.on("request", (request) => {
      const key = new URL(request.url()).pathname;
      if (key === endpoint + "/favorite" && request.method() === "PUT")
        writes++;
      if (key === endpoint && request.method() === "GET") visits++;
      if (key === endpoint + "/edit-snapshot") snapshots++;
    });
    await page.route("**/favorite*", async (route) => {
      if (route.request().method() !== "PUT") return route.continue();
      const saved = await route.fetch();
      expect((await saved.json()).data.is_favorite).toBe(target);
      await route.fulfill({ status: 503, json: { success: false } });
    });
    const receipt = page.waitForResponse(
      (r) =>
        new URL(r.url()).pathname === endpoint + "/favorite" &&
        r.request().method() === "PUT",
    );
    await button.click();
    expect((await receipt).status()).toBe(503);
    await expect(button).toBeEnabled();
    const list = await page.request.get("/api" + contacts, { headers });
    expect((await list.json()).data).toMatchObject([
      { id, is_favorite: target },
    ]);
    expect((await api(path + "/edit-snapshot")).is_favorite).toBe(false);
    expect
      .soft({ visits, writes, snapshots })
      .toEqual({ visits: 0, writes: 1, snapshots: 0 });
    await expect(button).toHaveText(target ? "Unfavorite" : "Favorite");
  });
}

for (const commitFirst of [true, false]) {
  test(`favorite recovery preserves catch-up dates, favorite committed first=${commitFirst}`, async ({
    page,
  }, info) => {
    const { api, contacts } = await setupEditor(page);
    const { id } = await api(contacts, {
      first_name: "Willow",
      last_talked_to: "2001-04-12T12:00:00Z",
      stay_in_touch_frequency_days: 7,
    });
    const path = contacts + "/" + id;
    const detail = "/api" + path;
    const favorite = detail + "/favorite";
    await page.goto(path);
    const button = page.getByRole("button", { name: /star (un)?favorite/i });
    await expect(button).toHaveText("Favorite");
    const summary = page.getByText(/Last talked .*Next due/);
    await expect(summary).toContainText("Last talked Apr 12, 2001");
    await page.waitForLoadState("networkidle");

    const started = Promise.withResolvers<void>();
    const captured = Promise.withResolvers<void>();
    const release = Promise.withResolvers<void>();
    let writes = 0;
    let reads = 0;
    let visits = 0;
    let marks = 0;
    page.on("request", (request) => {
      if (new URL(request.url()).pathname === detail + "/catchUp") marks++;
    });
    await page.route((url) => url.pathname === favorite, async (route) => {
      if (route.request().method() !== "PUT") {
        reads++;
        return route.continue();
      }
      writes++;
      if (!commitFirst) {
        started.resolve();
        await captured.promise;
      }
      const response = await route.fetch();
      expect((await response.json()).data.is_favorite).toBe(true);
      started.resolve();
      await captured.promise;
      await route.fulfill({ status: 503, json: { success: false } });
    });
    await page.route((url) => url.pathname === detail, async (route) => {
      visits++;
      const response = await route.fetch();
      const data = (await response.json()).data;
      expect(data.is_favorite).toBe(commitFirst);
      expect(data.last_talked_to).not.toContain("2001");
      captured.resolve();
      await release.promise;
      await route.fulfill({ response });
    });

    const lost = page.waitForResponse(
      (r) => new URL(r.url()).pathname === favorite && r.status() === 503,
    );
    await button.click();
    await started.promise;
    await page.getByRole("button", { name: /mark caught up/i }).click();
    await (await lost).finished();
    const current = await api(path + "/edit-snapshot");
    release.resolve();
    expect(current.is_favorite).toBe(true);
    const last = Date.parse(current.last_talked_to);
    const next = last + 7 * 86400000;
    expect(Date.parse(current.stay_in_touch_trigger_date)).toBe(next);
    const date = new Intl.DateTimeFormat("en-US", {
      timeZone: "UTC",
      month: "short",
      day: "numeric",
      year: "numeric",
    });
    await expect(button).toHaveText("Unfavorite");
    await expect(summary).toContainText("Last talked " + date.format(last));
    await expect(summary).toContainText("Next due " + date.format(next));
    expect({ writes, reads, marks, visits }).toEqual({
      writes: 1,
      reads: 1,
      marks: 1,
      visits: 1,
    });
    expect(await page.pageErrors()).toEqual([]);
    await page.screenshot({
      path: info.outputPath("favorite-catch-up.png"),
      animations: "disabled",
    });
  });
}
