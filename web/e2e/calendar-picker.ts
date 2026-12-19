import { expect, type Locator, type Page } from "@playwright/test";

// The first rendered option may be outside the visible part of the virtual
// list. Arrow keys scroll and wrap even when the target precedes today's date.
export async function pickCalendarOption(page: Page, select: Locator, label: RegExp) {
  await select.click();
  const active = page.locator(".ant-select-dropdown:visible").last().locator(".ant-select-item-option-active");
  for (let moves = 0; moves < 64; moves++) {
    if (label.test((await active.textContent()) ?? "")) {
      await page.keyboard.press("Enter");
      await expect(select).toHaveText(label);
      return;
    }
    await page.keyboard.press("ArrowDown");
  }
  throw new Error("option " + label + " not reachable");
}
