import { expect, type Locator, type Page } from "@playwright/test";

// Use the named option, even when the current value is outside the list
// (e.g. a legacy April 31). Do not walk every intervening day with key presses.
export async function pickCalendarOption(
  page: Page,
  select: Locator,
  label: RegExp,
) {
  const dropdown = page.locator(".ant-select-dropdown:visible");
  await expect(dropdown).toBeHidden();
  await select.click();
  // The list is mounted before the opening animation finishes. A click
  // during that transition can leave the old day selected and the list open.
  const option = dropdown.getByRole("option").filter({ hasText: label });
  await expect(option).toBeVisible();
  await expect(dropdown).toHaveCSS("opacity", "1");
  await expect(dropdown).toHaveCSS("transform", "none");
  await option.hover();
  await option.click();
  await expect(select).toHaveText(label);
  await expect(dropdown).toBeHidden();
}

export async function selectBirthdateType(page: Page, modal: Locator) {
  const type = modal.locator(".ant-form-item").filter({ hasText: "Date Type" }).locator(".ant-select");
  await type.click();
  // Ant Design mounts the options before the dropdown scales into place.
  // Clicking during that transition can leave the reminder switch off.
  const dropdown = page.locator(".ant-select-dropdown:visible");
  const birthdate = dropdown.locator(".ant-select-item-option").filter({ hasText: /^Birthdate$/ });
  await expect(birthdate).toBeVisible();
  await expect(dropdown).toHaveCSS("transform", "none");
  await expect(dropdown).toHaveCSS("opacity", "1");
  await birthdate.click();
  await expect(type).toHaveText("Birthdate");
}
