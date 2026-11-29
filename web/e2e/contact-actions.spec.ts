import { test, expect } from "@playwright/test";

const screenshotDirectory = process.env.CONTACT_ACTIONS_SCREENSHOT_DIR;

test("admin defines a contact action and the contact page links to the expanded URL", async ({ page }) => {
  await page.goto("/register");
  await page.getByPlaceholder("First name").fill("Action");
  await page.getByPlaceholder("Last name").fill("Admin");
  await page.getByPlaceholder("Email").fill(`contact-actions-${Date.now()}@example.com`);
  await page.getByPlaceholder(/password/i).fill("password123");
  await page.getByRole("button", { name: /create account/i }).click();
  await expect(page).toHaveURL(/\/vaults/, { timeout: 15000 });

  await page.goto("/settings/personalize");
  await page.getByText("Contact actions", { exact: true }).click();
  await page.getByRole("button", { name: /add item/i }).last().click();
  await page.getByPlaceholder("Label").fill("Compose mail");
  await page.getByPlaceholder(/URL template/).fill("myapp://compose?name={name}&nick={nickname}");
  await page.getByRole("button", { name: "Save" }).click();
  await expect(page.getByText("myapp://compose?name={name}&nick={nickname}")).toBeVisible();
  if (screenshotDirectory) {
    await page.screenshot({ path: `${screenshotDirectory}/personalize-contact-actions.png`, fullPage: true });
  }

  await page.goto("/vaults");
  await page.getByRole("button", { name: /new vault/i }).click();
  await page.getByPlaceholder(/e\.g\. family/i).fill("Actions Vault");
  await page.getByPlaceholder(/what is this vault/i).fill("Contact actions");
  await page.getByRole("button", { name: /create vault/i }).click();
  await expect(page).toHaveURL(/\/vaults\/[a-f0-9-]{36}$/, { timeout: 20000 });
  await page.goto(page.url() + "/contacts");
  await page.getByRole("button", { name: /add contact/i }).click();
  await page.getByPlaceholder("First name").fill("Jane");
  await page.getByPlaceholder("Last name").fill("O'Neil");
  await page.getByRole("button", { name: /create contact/i }).click();
  await expect(page).toHaveURL(/\/contacts\/[a-f0-9-]+$/, { timeout: 10000 });

  const actionLink = page.getByRole("link", { name: /Compose mail/ });
  await expect(actionLink).toHaveAttribute("href", "myapp://compose?name=Jane%20O%27Neil&nick=");
  if (screenshotDirectory) {
    await page.screenshot({ path: `${screenshotDirectory}/contact-detail-action-link.png` });
  }
});
