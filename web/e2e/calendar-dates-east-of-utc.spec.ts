import { test, expect, type Page } from "@playwright/test";
import { pickCalendarOption, selectBirthdateType } from "./calendar-picker";

// Calendar dates must not move when the browser is east of UTC. Every case here
// runs in Asia/Shanghai (UTC+8), where "local midnight" and "this morning" are
// still the previous day in UTC.
test.use({ timezoneId: "Asia/Shanghai" });

let counter = 0;

async function setupVault(page: Page, prefix: string) {
  const email = prefix + "-" + Date.now() + "-" + ++counter + "@example.com";
  await page.goto("/register");
  await page.getByPlaceholder("First name").fill("Calendar");
  await page.getByPlaceholder("Last name").fill("Tester");
  await page.getByPlaceholder("Email").fill(email);
  await page.getByPlaceholder(/password/i).fill("password123");
  await page.getByRole("button", { name: /create account/i }).click();
  await expect(page).toHaveURL(/\/vaults/, { timeout: 15000 });

  await page.getByRole("button", { name: /new vault/i }).click();
  await page.getByPlaceholder(/e\.g\. family/i).fill("Calendar Vault");
  await page.getByPlaceholder(/what is this vault/i).fill("Calendar dates east of UTC");
  await page.getByRole("button", { name: /create vault/i }).click();
  await expect(page).toHaveURL(/\/vaults\/[a-f0-9-]{36}$/, { timeout: 20000 });
  await page.waitForLoadState("networkidle");
  return page.url();
}

async function createContact(page: Page, vaultURL: string, firstName: string) {
  await page.goto(vaultURL.replace(/\/$/, "") + "/contacts");
  await page.getByRole("button", { name: /add contact/i }).click();
  await page.getByPlaceholder("First name").fill(firstName);
  await page.getByPlaceholder("Last name").fill("User");
  await page.getByRole("button", { name: /create contact/i }).click();
  await expect(page).toHaveURL(/\/contacts\/[a-f0-9-]+$/, { timeout: 10000 });
  const section = page
    .getByRole("navigation", { name: "Contact sections" })
    .getByRole("button", { name: "Notes and records", exact: true });
  await expect(section).toBeVisible({ timeout: 10000 });
  await section.click();
  await page.waitForLoadState("networkidle");
}

const monthNames = [
  "January",
  "February",
  "March",
  "April",
  "May",
  "June",
  "July",
  "August",
  "September",
  "October",
  "November",
  "December",
];
const monthAbbreviations = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

// The calendar date in Shanghai for an instant.
function shanghaiDate(instant: Date) {
  const shifted = new Date(instant.getTime() + 8 * 60 * 60 * 1000);
  return { year: shifted.getUTCFullYear(), month: shifted.getUTCMonth() + 1, day: shifted.getUTCDate() };
}

test("a loan's due date picked in the morning is the day that is shown", async ({ page }) => {
  // 07:30 in Shanghai: the same instant is 23:30 of the previous day in UTC.
  const today = shanghaiDate(new Date());
  const morningInShanghai = new Date(Date.UTC(today.year, today.month - 1, today.day, 7, 30) - 8 * 60 * 60 * 1000);
  await page.clock.setFixedTime(morningInShanghai);
  const vaultURL = await setupVault(page, "loan-due-date");
  await createContact(page, vaultURL, "LoanDueDate");

  const loansCard = page.locator(".ant-card").filter({ hasText: /^Loans/ });
  await expect(loansCard).toBeVisible({ timeout: 10000 });
  await loansCard.getByRole("button", { name: /add/i }).click();
  const modal = page.locator(".ant-modal").filter({ hasText: /add loan/i });
  await expect(modal).toBeVisible({ timeout: 5000 });
  await modal.locator(".ant-form-item").filter({ hasText: /category/i }).locator(".ant-select").click();
  await page.locator(".ant-select-dropdown:visible .ant-select-item-option").filter({ hasText: "Item" }).click();
  await modal.locator(".ant-form-item").filter({ hasText: /name/i }).first().locator("input").fill("Borrowed tent");
  await modal.locator(".ant-form-item").filter({ hasText: /item name/i }).locator("input").fill("Tent");
  await modal.locator(".ant-picker").click();
  await page.locator(".ant-picker-dropdown:visible .ant-picker-cell-today").click();
  const created = page.waitForResponse(
    (response) => response.url().includes("/loans") && response.request().method() === "POST",
  );
  await page.locator(".ant-modal-footer .ant-btn-primary").click();
  expect((await created).status()).toBeLessThan(400);

  // The default display format is "MMM D, YYYY" (utils/dateFormat.ts), so the
  // day is not zero-padded. Padding it made this test fail on days 1-9 only.
  const expected = "Due " + monthAbbreviations[today.month - 1] + " " + today.day + ", " + today.year;
  await expect(loansCard.getByText("Borrowed tent")).toBeVisible({ timeout: 10000 });
  await expect(loansCard.getByText(/Due [A-Z][a-z]{2} \d{1,2}, \d{4}/)).toHaveText(new RegExp(expected));

  // It is the stored value that is right, not only this render.
  await page.reload();
  await page
    .getByRole("navigation", { name: "Contact sections" })
    .getByRole("button", { name: "Notes and records", exact: true })
    .click();
  await expect(loansCard.getByText(/Due [A-Z][a-z]{2} \d{1,2}, \d{4}/)).toHaveText(new RegExp(expected), {
    timeout: 10000,
  });
});

test("a month and day reminder keeps its day on the vault dashboard", async ({ page }) => {
  // The day after tomorrow in Shanghai, so the reminder is upcoming.
  const target = shanghaiDate(new Date(Date.now() + 2 * 24 * 60 * 60 * 1000));
  const vaultURL = await setupVault(page, "reminder-day");
  await createContact(page, vaultURL, "ReminderDay");

  const remindersCard = page.locator(".ant-card").filter({ hasText: /Reminders/ });
  await expect(remindersCard).toBeVisible({ timeout: 10000 });
  await remindersCard.getByRole("button", { name: /add/i }).click();
  const modal = page.locator(".ant-modal").filter({ hasText: /reminder/i });
  await expect(modal).toBeVisible({ timeout: 5000 });
  await modal.getByLabel(/label/i).fill("Day that must not move");
  await modal.getByText("Month & day", { exact: true }).click();
  const compactSelects = modal.locator(".ant-space-compact .ant-select");
  await expect(compactSelects).toHaveCount(2, { timeout: 5000 });
  await pickCalendarOption(page, compactSelects.nth(0), new RegExp("^" + monthNames[target.month - 1] + "$"));
  await modal.locator(".ant-modal-header").click();
  await pickCalendarOption(page, compactSelects.nth(1), new RegExp("^0?" + target.day + "$"));
  await modal.locator(".ant-modal-header").click();
  await expect(compactSelects.nth(0)).toContainText(monthNames[target.month - 1]);
  await expect(compactSelects.nth(1)).toContainText(new RegExp("^0?" + target.day + "$"));
  const frequency = modal.locator(".ant-form-item").filter({ hasText: /frequency/i });
  await frequency.locator(".ant-select").click();
  await page
    .locator(".ant-select-dropdown")
    .last()
    .locator(".ant-select-item-option")
    .filter({ hasText: /yearly/i })
    .click();
  await modal.locator(".ant-modal-header").click();
  const created = page.waitForResponse(
    (response) => response.url().includes("/reminders") && response.request().method() === "POST",
  );
  await page.locator(".ant-modal-footer .ant-btn-primary").click();
  expect((await created).status()).toBeLessThan(400);

  await page.goto(vaultURL);
  // The dashboard lists the reminder as "label (contact)" with its date beside
  // it; the innermost element holding that label is the row.
  const reminderRow = page
    .locator("div")
    .filter({ has: page.getByText(/^Day that must not move \(/) })
    .last();
  await expect(reminderRow).toBeVisible({ timeout: 15000 });
  await expect(reminderRow).toContainText(
    new RegExp(monthAbbreviations[target.month - 1] + " 0?" + target.day + "(?!\\d)"),
  );
});

test("a saved important date matches its editor and linked reminder across New Year", async ({
  page,
}) => {
  const pageErrors: Error[] = [];
  page.on("pageerror", (error) => pageErrors.push(error));
  const vaultURL = await setupVault(page, "birthday-calendar-day");
  await createContact(page, vaultURL, "Birthday");
  const sections = page.getByRole("navigation", { name: "Contact sections" });
  const profile = sections.getByRole("button", { name: "Profile and contact" });
  await profile.click();
  const dates = page
    .locator(".ant-card")
    .filter({ hasText: "Important Dates" });
  await expect(dates).toBeVisible();
  // Start on January 2 and explicitly pick January 1 in the date editor.
  await page.clock.setFixedTime(new Date("2025-01-02T04:00:00Z"));
  await dates.getByRole("button", { name: /add/i }).click();
  const modal = page.locator(".ant-modal:visible");
  await expect(modal).toHaveCSS("transform", "none");
  await selectBirthdateType(page, modal);
  await expect(modal.getByRole("switch")).toBeChecked();
  // Let the date type dropdown close before interacting with the day list.
  await expect(page.locator(".ant-select-dropdown:visible")).toHaveCount(0);
  const fields = modal.locator(".ant-space-compact .ant-select");
  await expect(fields).toHaveText(["2025", "January", "2"]);
  // Move from the selected day by keyboard and verify the target before saving.
  await fields.nth(2).click();
  const activeDay = page.locator(
    ".ant-select-dropdown:visible .ant-select-item-option-active",
  );
  await expect(activeDay).toHaveText("2");
  await page.keyboard.press("ArrowUp");
  await expect(activeDay).toHaveText("1");
  await page.keyboard.press("Enter");
  await expect(fields).toHaveText(["2025", "January", "1"]);
  await expect(modal.getByRole("switch")).toBeChecked();
  const saved = page.waitForResponse(
    (response) =>
      response.url().endsWith("/dates") &&
      response.request().method() === "POST",
  );
  await modal.getByRole("button", { name: /ok/i }).click();
  const response = await saved;
  expect(response.ok()).toBe(true);
  const birthday = { year: 2025, month: 1, day: 1, remind_me: true };
  expect(response.request().postDataJSON()).toMatchObject(birthday);
  expect((await response.json()).data).toMatchObject(birthday);
  const displayedDate = dates.getByText("Jan 1, 2025", { exact: true });
  await expect(displayedDate).toBeVisible();
  await page.reload();
  await profile.click();
  await expect(displayedDate).toBeVisible();
  await dates.getByRole("button", { name: /edit/i }).click();
  await expect(fields).toHaveText(["2025", "January", "1"]);
  await modal.getByRole("button", { name: /cancel/i }).click();
  await sections
    .getByRole("button", { name: "Notes and records", exact: true })
    .click();
  const reminders = page.locator(".ant-card").filter({ hasText: "Reminders" });
  await expect(reminders.getByText("Birthdate")).toBeVisible();
  await expect(
    reminders.getByText("Jan 1, 2025", { exact: true }),
  ).toBeVisible();
  expect(pageErrors).toEqual([]);
});

for (const example of [
  { year: 1582, month: 10, day: 10, savedDay: 10, display: "Oct 10, 1582" },
  { year: 1999, month: 4, day: 31, savedDay: 30, display: "Apr 30, 1999" },
  {
    year: 1999,
    month: 4,
    day: 1,
    savedDay: 30,
    display: "Apr 30, 1999",
    keyboard: true,
  },
]) {
  const title = example.keyboard
    ? "an important date follows consecutive arrow keys through the end of April"
    : `an important date without a lunar preview stays editable (${example.year})`;
  test(title, async ({ page }) => {
    const errors: Error[] = [];
    page.on("pageerror", (error) => errors.push(error));
    const vaultURL = await setupVault(page, "historical-calendar-day");
    await createContact(page, vaultURL, "Historical");
    const headers = {
      Authorization:
        "Bearer " + (await page.evaluate(() => localStorage.getItem("token"))),
    };
    const preferences = await page.request.put("/api/settings/preferences", {
      headers,
      data: { enable_alternative_calendar: true },
    });
    expect(preferences.status()).toBe(200);
    expect(await preferences.json()).toMatchObject({
      data: { enable_alternative_calendar: true },
    });
    const path = "/api" + new URL(page.url()).pathname + "/dates";
    const { year, month, day, display } = example;
    const invalid = day === 31;
    const data = {
      label: "Archive",
      date_precision: "full",
      calendar_type: "gregorian",
      year,
      month,
      day: invalid ? 29 : day,
    };
    const created = await page.request.post(path, { headers, data });
    expect(created.status()).toBe(201);
    const record = (await created.json()).data;
    expect(record).toMatchObject(data);
    if (invalid) {
      // Only substitute the legacy read. Writes must still use the real API.
      const rejected = await page.request.put(path + "/" + record.id, {
        headers,
        data: { ...data, day },
      });
      expect(rejected.status()).toBe(400);
      await page.route(path, (route) =>
        route.fulfill({
          json: { success: true, data: [{ ...record, day }] },
        }),
      );
    }
    await page.reload();
    await page
      .getByRole("navigation", { name: "Contact sections" })
      .getByRole("button", { name: "Profile and contact" })
      .click();
    const dates = page
      .locator(".ant-card")
      .filter({ hasText: "Important Dates" });
    await expect(dates.getByText("Archive")).toBeVisible();
    await dates.getByRole("button", { name: /edit/i }).click();
    const modal = page.locator(".ant-modal:visible");
    await expect(modal).toHaveCSS("transform", "none");
    const fields = modal.locator(".ant-space-compact .ant-select");
    await expect(fields).toHaveText([
      String(year),
      monthNames[month - 1],
      String(day),
    ]);
    await expect(
      modal.getByText("Chinese Lunar", { exact: true }),
    ).toBeVisible();
    const preview = modal.getByText(/Chinese Lunar:/);
    if (example.keyboard) {
      await expect(preview).toBeVisible();
      const dropdown = page.locator(".ant-select-dropdown:visible");
      const active = dropdown.locator(".ant-select-item-option-active");
      // A held arrow must not lose a step while the list scrolls. Cancel
      // the year change and commit the day through the real date editor.
      for (const { field, start, end, key } of [
        { field: fields.first(), start: "1999", end: "2028", key: "Escape" },
        { field: fields.last(), start: "1", end: "30", key: "Enter" },
      ]) {
        await field.click();
        await expect(active).toHaveText(start);
        await expect(dropdown).toHaveCSS("transform", "none");
        for (let step = 0; step < 29; step++) {
          await page.keyboard.press("ArrowDown");
        }
        expect(errors).toEqual([]);
        await expect(active).toHaveText(end);
        await expect(active).toBeInViewport();
        await page.keyboard.press(key);
        await expect(dropdown).toBeHidden();
      }
      await expect(fields).toHaveText(["1999", "April", "30"]);
    } else {
      await expect(preview).toHaveCount(0);
    }
    if (invalid) {
      await page.unroute(path);
      await pickCalendarOption(page, fields.nth(2), /^30$/);
      await expect(modal.getByText(/Chinese Lunar:/)).toBeVisible();
    }
    const updated = page.waitForResponse(
      (response) =>
        response.url().endsWith(path + "/" + record.id) &&
        response.request().method() === "PUT",
    );
    await modal.getByRole("button", { name: /ok/i }).click();
    const response = await updated;
    expect(response.status()).toBe(200);
    const expected = { ...data, day: example.savedDay };
    expect(response.request().postDataJSON()).toMatchObject(expected);
    expect((await response.json()).data).toMatchObject(expected);
    await expect(dates.getByText(display, { exact: true })).toBeVisible();
    const reloaded = await page.request.get(path, { headers });
    expect(reloaded.status()).toBe(200);
    expect((await reloaded.json()).data).toMatchObject([
      { ...expected, id: record.id },
    ]);
    expect(errors).toEqual([]);
  });
}

for (const reload of [true, false]) {
  const mode = reload ? "after a reload" : "without a reload";
  test(`turning off the yearly reminder keeps a just-edited birthday ${mode}`, async ({
    page,
  }) => {
    const errors: Error[] = [];
    page.on("pageerror", (error) => errors.push(error));
    const vaultURL = await setupVault(page, "birthday-reminder");
    await createContact(page, vaultURL, "Birthday");
    const headers = {
      Authorization:
        "Bearer " + (await page.evaluate(() => localStorage.getItem("token"))),
    };
    const path = "/api" + new URL(page.url()).pathname;
    const read = async (url: string) => {
      const response = await page.request.get(url, { headers });
      expect(response.status()).toBe(200);
      return (await response.json()).data;
    };
    const preferences = await page.request.put("/api/settings/preferences", {
      headers,
      data: { timezone: "Asia/Shanghai" },
    });
    expect((await preferences.json()).data.timezone).toBe("Asia/Shanghai");
    const types = await read(
      "/api" + new URL(vaultURL).pathname + "/settings/dateTypes",
    );
    const birthdate = types.find(
      (type: { internal_type: string }) => type.internal_type === "birthdate",
    );
    const original = { year: 2025, month: 1, day: 1, remind_me: true };
    const created = await page.request.post(path + "/dates", {
      headers,
      data: {
        ...original,
        label: "Birthdate",
        calendar_type: "gregorian",
        date_precision: "full",
        contact_important_date_type_id: birthdate.id,
      },
    });
    expect(created.status()).toBe(201);
    const { id } = (await created.json()).data;
    const profile = page
      .getByRole("navigation", { name: "Contact sections" })
      .getByRole("button", { name: "Profile and contact" });
    const dates = page
      .locator(".ant-card")
      .filter({ hasText: "Important Dates" });
    const modal = page.locator(".ant-modal:visible");
    await page.reload();
    await profile.click();
    await expect(dates.getByText("Jan 1, 2025", { exact: true })).toBeVisible();
    await dates.getByRole("button", { name: /edit/i }).click();
    const fields = modal.locator(".ant-space-compact .ant-select");
    await expect(fields).toHaveText(["2025", "January", "1"]);
    await pickCalendarOption(page, fields.nth(2), /^2$/);
    const put = (url: string) =>
      page.waitForResponse(
        (r) => r.url().endsWith(url) && r.request().method() === "PUT",
      );
    const dateSave = put(path + "/dates/" + id);
    await modal.getByRole("button", { name: /ok/i }).click();
    const saved = await dateSave;
    const edited = { ...original, day: 2 };
    expect(saved.status()).toBe(200);
    expect(saved.request().postDataJSON()).toMatchObject({
      year: 2025,
      month: 1,
      day: 2,
    });
    expect(saved.request().postDataJSON()).not.toHaveProperty("remind_me");
    expect((await saved.json()).data).toMatchObject(edited);
    await expect(modal).toBeHidden();
    const newDay = dates.getByText("Jan 2, 2025", { exact: true });
    await expect(newDay).toBeVisible();
    expect(await read(path + "/dates")).toMatchObject([{ id, ...edited }]);
    expect(await read(path + "/reminders")).toHaveLength(1);
    if (reload) {
      await page.reload();
      await profile.click();
      await expect(newDay).toBeVisible();
    }

    await page
      .getByRole("button", { name: "edit Edit", exact: true })
      .first()
      .click();
    const birthday = modal
      .locator(".ant-form-item")
      .filter({
        has: page.locator("label").filter({ hasText: /^Birthdate$/ }),
      })
      .last();
    const selectors = birthday.locator(".ant-space-compact .ant-select");
    await expect(selectors).toHaveCount(3);
    expect
      .soft(await selectors.allTextContents())
      .toEqual(["2025", "January", "2"]);
    const toggle = modal
      .locator(".ant-space")
      .filter({ hasText: "Remind me yearly" })
      .getByRole("switch")
      .first();
    await expect(toggle).toBeChecked();
    await toggle.click();
    await expect(toggle).not.toBeChecked();
    const profileSave = put(path);
    await modal.getByRole("button", { name: "Save" }).click();
    const result = await profileSave;
    expect(result.status()).toBe(200);
    const expected = { ...edited, remind_me: false };
    expect
      .soft(result.request().postDataJSON().important_date_changes)
      .toMatchObject({
        create: [],
        update: [{ id, important_date: expected }],
        delete: [],
      });
    await expect(modal).toBeHidden();
    await page.reload();
    await profile.click();
    await expect(
      dates.getByRole("heading", { name: /Birthdate/ }),
    ).toBeVisible();
    expect
      .soft(await read(path + "/dates"))
      .toMatchObject([{ id, ...expected }]);
    expect
      .soft((await read(path)).important_dates)
      .toMatchObject([{ id, ...expected }]);
    expect.soft(await read(path + "/reminders")).toEqual([]);
    await expect(newDay).toBeVisible();
    expect(errors).toEqual([]);
  });
}
