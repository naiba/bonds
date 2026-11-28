import { test, expect } from '@playwright/test';

let counter = 0;

function uniqueEmail(prefix: string): string {
  return `${prefix}-${Date.now()}-${++counter}-${Math.random().toString(36).slice(2, 6)}@example.com`;
}

async function registerAndLogin(page: import('@playwright/test').Page, prefix = 'vault') {
  const email = uniqueEmail(prefix);
  await page.goto('/register');
  await page.getByPlaceholder('First name').fill('Vault');
  await page.getByPlaceholder('Last name').fill('Tester');
  await page.getByPlaceholder('Email').fill(email);
  await page.getByPlaceholder(/password/i).fill('password123');
  await page.getByRole('button', { name: /create account/i }).click();
  await expect(page).toHaveURL(/\/vaults/, { timeout: 10000 });
}

async function registerAndCreateVault(page: import('@playwright/test').Page, prefix: string) {
  await registerAndLogin(page, prefix);

  await page.getByRole('button', { name: /new vault/i }).click();
  await page.getByPlaceholder(/e\.g\. family/i).fill('Test Vault');
  await page.getByPlaceholder(/what is this vault/i).fill('For testing');
  await page.getByRole('button', { name: /create vault/i }).click();
  await expect(page).toHaveURL(/\/vaults\/[a-f0-9-]{36}$/, { timeout: 20000 });
  await page.waitForLoadState('networkidle');
}

function getVaultUrl(page: import('@playwright/test').Page): string {
  return page.url();
}

async function goToContacts(page: import('@playwright/test').Page) {
  // Issue #63: Dashboard 重写后 'View all contacts' 链接已移除，改用 URL 导航
  await page.goto(page.url().replace(/\/$/, '') + '/contacts');
  await expect(page).toHaveURL(/\/contacts/, { timeout: 5000 });
}

async function createContact(page: import('@playwright/test').Page, firstName: string, lastName: string) {
  await page.getByRole('button', { name: /add contact/i }).click();
  await page.getByPlaceholder('First name').fill(firstName);
  await page.getByPlaceholder('Last name').fill(lastName);
  await page.getByRole('button', { name: /create contact/i }).click();
  await expect(page).toHaveURL(/\/contacts\/[a-f0-9-]+$/, { timeout: 10000 });
  await expect(page.getByText(`${firstName} ${lastName}`).first()).toBeVisible({ timeout: 10000 });
}

test.describe('Vaults', () => {
  test('should show empty vault list after registration', async ({ page }) => {
    await registerAndLogin(page, 'vault-empty');
    await expect(page).toHaveURL(/\/vaults/);
  });

  test('should create a new vault', async ({ page }) => {
    await registerAndLogin(page, 'vault-create');
    await page.getByRole('button', { name: /new vault/i }).click();
    await page.getByPlaceholder(/e\.g\. family/i).fill('Personal');
    await page.getByPlaceholder(/what is this vault/i).fill('My personal contacts');
    await page.getByRole('button', { name: /create vault/i }).click();
    // Fix: nav now also shows vault name, so getByText matches 2 elements. Use heading role for precision.
    await expect(page.getByRole('heading', { name: 'Personal' })).toBeVisible({ timeout: 10000 });
  });

  test('should navigate to vault detail', async ({ page }) => {
    await registerAndLogin(page, 'vault-detail');

    await page.getByRole('button', { name: /new vault/i }).click();
    await page.getByPlaceholder(/e\.g\. family/i).fill('Work');
    await page.getByPlaceholder(/what is this vault/i).fill('Work contacts');
    await page.getByRole('button', { name: /create vault/i }).click();
    await expect(page).toHaveURL(/\/vaults\/[a-f0-9-]{36}$/, { timeout: 10000 });
  });
});

test.describe('Vault - Most Consulted', () => {
  test('most consulted contact link navigates correctly', async ({ page }) => {
    await registerAndCreateVault(page, 'vault-mc');
    const vaultUrl = getVaultUrl(page);

    // Create a contact
    await goToContacts(page);
    await createContact(page, 'MC', 'Test');

    // Extract the contact ID from the URL
    const contactUrl = page.url();
    const contactMatch = contactUrl.match(/\/contacts\/([a-f0-9-]+)$/);
    expect(contactMatch).toBeTruthy();
    const contactId = contactMatch![1];

    // Visit the contact detail page multiple times to increment view count
    for (let i = 0; i < 3; i++) {
      await page.goto(contactUrl);
      await page.waitForLoadState('networkidle');
      await expect(page.getByText('MC Test').first()).toBeVisible({ timeout: 30000 });
    }

    // Navigate back to vault dashboard
    await page.goto(vaultUrl);
    await page.waitForLoadState('networkidle');

    // Issue #63: Dashboard 重写后 Most Consulted 使用 SidebarSection + div 而非 .ant-card + .ant-list-item
    const mostConsultedSection = page.getByText('Most Consulted').locator('..');
    await expect(mostConsultedSection).toBeVisible({ timeout: 10000 });

    const contactEntry = page.locator('.vault-sidebar-contact').filter({ hasText: 'MC Test' }).first();
    await expect(contactEntry).toBeVisible({ timeout: 15000 });

    await contactEntry.click();

    // Verify navigation goes to a valid contact URL (NOT /contacts/undefined)
    await expect(page).toHaveURL(new RegExp(`/vaults/[a-f0-9-]+/contacts/${contactId}$`), { timeout: 10000 });

    // Verify the contact name is visible on the detail page
    await expect(page.getByText('MC Test').first()).toBeVisible({ timeout: 10000 });
  });
});

// Issue #306: the E2E server has no SMTP, so email verification is not
// required (PR #308). Adding a vault user must keep the invitation and show
// its link instead of failing.
test.describe('Vault invitations', () => {
  test('shares the invite link when the invitation email cannot be sent', async ({ page, browser, baseURL }) => {
    await registerAndCreateVault(page, 'vault-invite-link');
    await page.goto(getVaultUrl(page) + '/settings');
    await page.getByRole('tab', { name: 'Users' }).click();
    const inviteeEmail = uniqueEmail('vault-invitee');
    const addUserCard = page.locator('.ant-card').filter({ hasText: 'Add User' });
    await addUserCard.getByPlaceholder('Email').fill(inviteeEmail);
    await addUserCard.getByRole('button', { name: /add/i }).click();

    const dialog = page.getByRole('dialog');
    await expect(dialog.getByText('Share this link with the invited user.', { exact: false })).toBeVisible({ timeout: 10000 });
    const inviteLink = await dialog.locator('code').innerText();
    expect(inviteLink).toMatch(/\/accept-invite\?token=[0-9a-f-]{36}$/);
    await dialog.getByRole('button', { name: 'OK' }).click();

    const pending = page.locator('.ant-card').filter({ hasText: 'Pending' });
    await expect(pending.getByText(inviteeEmail)).toBeVisible();
    await expect(pending.getByText('Copy invite link')).toBeVisible();
    await expect(pending.getByRole('button', { name: 'Resend' })).toBeVisible();

    const inviteeContext = await browser.newContext({ baseURL });
    const invitee = await inviteeContext.newPage();
    const acceptURL = new URL(inviteLink);
    await invitee.goto(acceptURL.pathname + acceptURL.search);
    await invitee.getByPlaceholder('First Name').fill('Invited');
    await invitee.getByPlaceholder('Password').fill('password123');
    await invitee.getByRole('button', { name: 'Create Account' }).click();
    await expect(invitee).toHaveURL(/\/login/, { timeout: 10000 });
    await invitee.getByPlaceholder('Email').fill(inviteeEmail);
    await invitee.getByPlaceholder('Password').fill('password123');
    await invitee.getByRole('button', { name: 'Sign in', exact: true }).click();
    await expect(invitee).toHaveURL(/\/vaults/, { timeout: 10000 });
    await expect(invitee.getByText('Test Vault').first()).toBeVisible({ timeout: 10000 });
    await inviteeContext.close();
  });
});
