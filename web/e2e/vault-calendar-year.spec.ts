import { test, expect, type APIRequestContext } from "@playwright/test";
import { apiUrl } from "./api-base-url";

test.use({ timezoneId: "UTC", viewport: { width: 1480, height: 1180 } });

async function calendarReader(request: APIRequestContext) {
  const user = await request.post(apiUrl("/auth/register"), {
    data: {
      first_name: "Calendar",
      last_name: "Reader",
      email: crypto.randomUUID() + "@example.test",
      password: "calendar-test-only",
    },
  });
  expect(user.ok()).toBeTruthy();
  const token = (await user.json()).data.token;
  const headers = { Authorization: "Bearer " + token };
  async function save(path: string, data: object, method = "POST") {
    const response = await request.fetch(apiUrl(path), {
      method,
      headers,
      data,
    });
    expect(response.ok(), path).toBeTruthy();
    return (await response.json()).data;
  }
  const vault = "/vaults/" + (await save("/vaults", { name: "Calendar" })).id;
  return { token, headers, save, vault };
}

for (const [initial, latest] of [
  [4, 4],
  [4, 5],
  [5, 4],
]) {
  test(
    "annual calendar reads one version across months " +
      initial +
      " to " +
      latest,
    async ({ request, page }, info) => {
      const { token, save, vault } = await calendarReader(request);
      const contact = await save(vault + "/contacts", {
        first_name: "June",
        last_name: "Bird",
      });
      const path = vault + "/contacts/" + contact.id + "/dates";
      const date = {
        label: "Birthday",
        year: 1992,
        month: initial,
        day: 9,
        date_precision: "full",
        calendar_type: "gregorian",
        remind_me: true,
      };
      const entry = await save(path, date);
      await page.addInitScript(
        (value) => localStorage.setItem("token", value),
        token,
      );
      await page.clock.setFixedTime(new Date("2028-01-10T12:00:00Z"));
      const year = page.getByText("Year", { exact: true });
      const panel = page.locator(".ant-picker-month-panel");
      const badges = panel.locator(".ant-badge-status-text");
      const pair = ["1 Important Dates", "1 Reminders"];
      for (const [index, month] of [initial, latest].entries()) {
        await page.goto(vault + "/calendar");
        await expect(year).toBeVisible();
        await page.waitForLoadState("networkidle");
        const calls: string[] = [];
        // Finish the edit after the server has read the year but before the
        // browser can render it. A refresh must show the new version alone.
        const pattern = (url: URL) =>
          url.pathname.startsWith("/api" + vault + "/calendar");
        await page.route(pattern, async (route) => {
          const url = new URL(route.request().url());
          calls.push(url.pathname + url.search);
          const response = await route.fetch();
          expect(response.ok()).toBeTruthy();
          if (
            index === 0 &&
            initial !== latest &&
            url.searchParams.has("year")
          ) {
            await save(
              path + "/" + entry.id,
              { ...date, month: latest },
              "PUT",
            );
          }
          await route.fulfill({ response });
        });
        await year.click();
        await expect(panel).toBeVisible();
        await expect.poll(() => calls.length).toBeGreaterThan(0);
        await page.waitForLoadState("networkidle");
        expect(calls).toEqual(["/api" + vault + "/calendar?year=2028"]);
        await expect(badges).toHaveText(pair);
        await expect(
          panel
            .locator("td.ant-picker-cell-in-view")
            .nth(month - 1)
            .locator(".ant-badge-status-text"),
        ).toHaveText(pair);
        await page.screenshot({
          path: info.outputPath(
            index === 0 ? "annual-snapshot.png" : "annual-refresh.png",
          ),
          fullPage: true,
        });
        await page.unroute(pattern);
      }
    },
  );
}

test("annual calendar retains both lunar occurrences and every monthly reminder", async ({
  page,
  request,
}, info) => {
  const { token, save, vault } = await calendarReader(request);
  const contact = await save(vault + "/contacts", { first_name: "Luna" });
  const path = vault + "/contacts/" + contact.id;
  await save(path + "/dates", {
    label: "Lunar November",
    calendar_type: "lunar",
    original_month: 11,
    original_day: 15,
    remind_me: true,
  });
  await save(path + "/reminders", {
    label: "Monthly call",
    type: "recurring_month",
    frequency_number: 1,
    year: 2026,
    month: 1,
    day: 12,
  });
  await page.addInitScript(
    (value) => localStorage.setItem("token", value),
    token,
  );
  await page.clock.setFixedTime(new Date("2026-01-10T12:00:00Z"));
  await page.goto(vault + "/calendar");
  await page.getByText("Year", { exact: true }).click();
  const cells = page.locator(
    ".ant-picker-month-panel td.ant-picker-cell-in-view",
  );
  await expect(cells).toHaveCount(12);
  for (let i = 0; i < 12; i++) {
    await expect(cells.nth(i).locator(".ant-badge-status-text")).toHaveText(
      i === 0 || i === 11
        ? ["1 Important Dates", "2 Reminders"]
        : ["1 Reminders"],
    );
  }
  await page.screenshot({
    path: info.outputPath("annual-occurrences.png"),
    fullPage: true,
  });
});

test("calendar definitions preserve an imported reminder with no date", async ({
  request,
}) => {
  const { headers, vault } = await calendarReader(request);
  const reminder = {
    uuid: crypto.randomUUID(),
    properties: {
      title: "Call annually",
      frequency_type: "year",
      frequency_number: 1,
      initial_date: "unknown",
    },
  };
  const contact = {
    uuid: crypto.randomUUID(),
    properties: { first_name: "River" },
    data: [{ type: "reminders", values: [reminder] }],
  };
  const source = {
    version: "1.0-preview.1",
    account: { data: [{ type: "contacts", values: [contact] }] },
  };
  const imported = await request.post(
    apiUrl(vault + "/settings/import/monica"),
    {
      headers,
      multipart: {
        file: {
          name: "reminders.json",
          mimeType: "application/json",
          buffer: Buffer.from(JSON.stringify(source)),
        },
      },
    },
  );
  expect(imported.ok()).toBeTruthy();
  expect((await imported.json()).data.imported_reminders).toBe(1);
  async function get(path: string) {
    const response = await request.get(apiUrl(vault + path), { headers });
    expect(response.ok()).toBeTruthy();
    return (await response.json()).data;
  }
  const contacts = await get("/contacts");
  expect(contacts).toHaveLength(1);
  const saved = await get("/contacts/" + contacts[0].id + "/reminders");
  expect(saved).toHaveLength(1);
  expect(saved[0].id).toBeGreaterThan(0);
  expect((await get("/calendar")).reminders).toMatchObject([
    {
      id: saved[0].id,
      contact_id: contacts[0].id,
      contact_name: "River",
      label: "Call annually",
      year: null,
      month: null,
      day: null,
    },
  ]);
  for (const query of ["?month=1", "?year=2027", "?year=2027&month=1"]) {
    expect(await get("/calendar" + query)).toMatchObject({
      important_dates: [],
      reminders: [],
    });
  }
});

for (const [timezone, clock, day, following] of [
  ["Asia/Shanghai", "2026-01-14T18:00:00Z", "2026-01-15", "2026-02-15"],
  ["Asia/Shanghai", "2026-01-31T18:00:00Z", "2026-02-01", "2026-03-01"],
  ["America/New_York", "2026-01-01T03:00:00Z", "2025-12-31", "2026-01-31"],
]) {
  test(`viewer calendar starts on ${day} in ${timezone}`, async ({
    page,
    request,
  }, info) => {
    const { vault, token, save } = await calendarReader(request);
    await save("/settings/preferences", { timezone }, "PUT");
    await page.addInitScript(
      (value) => localStorage.setItem("token", value),
      token,
    );
    await page.clock.setFixedTime(new Date(clock));
    const gate = Promise.withResolvers<void>();
    await page.route("/api/settings/preferences", async (route) => {
      await gate.promise;
      await route.continue();
    });
    const calls: string[] = [];
    const calendar = "/api" + vault + "/calendar/years/";
    page.on("request", (req) => {
      const path = new URL(req.url()).pathname;
      if (path.startsWith(calendar)) calls.push(path);
    });
    const ready = page.waitForResponse(
      (res) =>
        new URL(res.url()).pathname === "/api/settings/preferences" && res.ok(),
    );
    try {
      await page.goto(vault + "/calendar");
      await expect(
        page.getByRole("heading", { name: "Calendar", exact: true }),
      ).toBeVisible();
      expect.soft(calls).toEqual([]);
    } finally {
      gate.resolve();
    }
    await ready;
    const selected = page.locator("td.ant-picker-cell-selected");
    await expect(selected).toHaveAttribute("title", day);
    await expect(page.locator("td.ant-picker-cell-today")).toHaveAttribute(
      "title",
      day,
    );
    function monthPath(date: string) {
      const [year, month] = date.split("-").map(Number);
      return calendar + year + "/months/" + month;
    }
    await expect.poll(() => calls).toEqual([monthPath(day)]);
    await page.screenshot({
      path: info.outputPath("viewer-calendar.png"),
      animations: "disabled",
    });
    await page.getByRole("button", { name: "Next month" }).click();
    await expect(selected).toHaveAttribute("title", following);
    await expect
      .poll(() => calls)
      .toEqual([monthPath(day), monthPath(following)]);
    expect(await page.pageErrors()).toEqual([]);
  });
}
