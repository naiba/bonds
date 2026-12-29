import { test, expect } from "@playwright/test";
import { apiUrl } from "./api-base-url";

for (const timezoneId of ["Pacific/Apia", "UTC", "Asia/Shanghai"]) {
  test.describe(timezoneId, () => {
    test.use({ timezoneId, viewport: { width: 1460, height: 1100 } });

    for (const year of [2011, 2012]) {
      test(`December ${year} has a separate cell and detail for every calendar day`, async ({
        page,
        request,
      }, testInfo) => {
        let token = "";
        async function create(path: string, data: Record<string, unknown>) {
          const response = await request.post(apiUrl(path), {
            data,
            headers: token ? { Authorization: `Bearer ${token}` } : {},
          });
          expect(response.ok()).toBeTruthy();
          return (await response.json()).data;
        }

        token = (
          await create("/auth/register", {
            first_name: "Calendar",
            last_name: "Reader",
            email: `calendar-${crypto.randomUUID()}@example.org`,
            password: "calendar-test-only",
          })
        ).token;
        const vault =
          "/vaults/" + (await create("/vaults", { name: "Calendar" })).id;
        const contacts = vault + "/contacts";
        const contact = await create(contacts, {
          first_name: "Calendar",
          last_name: "Example",
        });
        for (const day of [29, 30, 31]) {
          const saved = await create(`${contacts}/${contact.id}/dates`, {
            label: "Archive" + day,
            year: 2011,
            month: 12,
            day,
            date_precision: "full",
            calendar_type: "gregorian",
            remind_me: day === 30,
          });
          expect(saved.day).toBe(day);
        }

        await page.addInitScript(
          (value) => localStorage.setItem("token", value),
          token,
        );
        // The grid follows the saved zone even when UTC is in November.
        const preferences = await request.put(apiUrl("/settings/preferences"), {
          headers: { Authorization: `Bearer ${token}` },
          data: { timezone: timezoneId },
        });
        expect(preferences.ok()).toBeTruthy();
        const offset =
          timezoneId === "Pacific/Apia"
            ? year === 2011
              ? "-10:00"
              : "+14:00"
            : timezoneId === "Asia/Shanghai"
              ? "+08:00"
              : "Z";
        await page.clock.setFixedTime(
          new Date(`${year}-12-01T01:00:00${offset}`),
        );
        await page.goto(vault + "/calendar");
        const cells = page.locator("td.ant-picker-cell-in-view");
        await expect(cells.getByText(/Archive29/)).toBeVisible();
        await expect(
          cells.and(page.locator(".ant-picker-cell-today")),
        ).toHaveAttribute("title", `${year}-12-01`);
        expect(
          await cells.evaluateAll((elements) =>
            elements.map((element) => element.getAttribute("title")),
          ),
        ).toEqual(
          Array.from(
            { length: 31 },
            (_, i) => `${year}-12-${String(i + 1).padStart(2, "0")}`,
          ),
        );

        for (const day of [29, 30, 31]) {
          const key = `${year}-12-${day}`;
          const cell = page.locator(
            `td.ant-picker-cell-in-view[title="${key}"]`,
          );
          const entries = Array(day === 30 ? 2 : 1).fill(
            `Calendar Example - Archive${day}`,
          );
          await expect(cell.locator("li")).toHaveText(entries);
          const detail = page.waitForResponse((response) =>
            response.url().includes("/days/"),
          );
          await cell.locator("li").first().click();
          const response = await detail;
          expect(response.status()).toBe(200);
          expect(new URL(response.url()).pathname).toBe(
            `/api${vault}/calendar/years/${year}/months/12/days/${day}`,
          );
          const dialog = page.getByRole("dialog");
          await expect(dialog).toContainText(key);
          await expect(dialog.locator(".ant-badge-status-text")).toHaveText(
            entries,
          );
          if (day === 30) {
            await expect(
              dialog.locator(".ant-badge-status-warning"),
            ).toHaveCount(1);
            await page.screenshot({
              path: testInfo.outputPath("calendar-day.png"),
              fullPage: true,
              animations: "disabled",
            });
          }
          await page.keyboard.press("Escape");
          await expect(dialog).toBeHidden();
        }
      });
    }
  });
}
