import { test, expect } from '@playwright/test';
import { apiUrl } from './api-base-url';
import { E2E_ADMIN_EMAIL, E2E_ADMIN_PASSWORD } from './admin-test-account';

// Admin tests mutate shared instance-wide state and therefore run in order.
test.describe.configure({ mode: 'serial' });

const PASSWORD = E2E_ADMIN_PASSWORD;

type LoginResponse = {
  data?: {
    token?: string;
  };
};

type CurrentUserResponse = {
  data?: {
    is_instance_administrator?: boolean;
  };
};

async function registerUser(page: import('@playwright/test').Page, email: string, firstName = 'Test', lastName = 'User') {
  await page.goto('/register');
  await page.getByPlaceholder('First name').fill(firstName);
  await page.getByPlaceholder('Last name').fill(lastName);
  await page.getByPlaceholder('Email').fill(email);
  await page.getByPlaceholder(/password/i).fill(PASSWORD);
  await page.getByRole('button', { name: /create account/i }).click();
  await expect(page).toHaveURL(/\/vaults/, { timeout: 10000 });
}

async function loginUser(
  page: import('@playwright/test').Page,
  email: string,
  expectedInstanceAdmin = true,
) {
  await page.context().clearCookies();
  await page.goto('/login');
  await page.evaluate(() => {
    window.localStorage.removeItem('token');
    window.sessionStorage.clear();
  });

  const loginResponse = await page.request.post(apiUrl('/auth/login'), {
    headers: { 'Content-Type': 'application/json' },
    data: {
      email,
      password: PASSWORD,
    },
  });
  expect(loginResponse.ok()).toBeTruthy();
  const loginBody = (await loginResponse.json()) as LoginResponse;
  const token = loginBody.data?.token;
  if (!token) {
    throw new Error('Login response missing token');
  }

  await page.evaluate((authToken: string) => {
    window.localStorage.setItem('token', authToken);
  }, token);

  const meResponse = page.waitForResponse(
    (resp) => resp.url().includes('/api/auth/me') && resp.request().method() === 'GET' && resp.status() < 400,
    { timeout: 10000 },
  );
  await page.goto('/vaults');
  const meBody = (await (await meResponse).json()) as CurrentUserResponse;
  expect(meBody.data?.is_instance_administrator).toBe(expectedInstanceAdmin);
  await expect(page).toHaveURL(/\/vaults/, { timeout: 10000 });
  await page.waitForLoadState('networkidle');
}

async function saveAdminSettings(page: import('@playwright/test').Page) {
  // Reloading an already idle page can cancel the PUT before it reaches the server.
  const saved = page.waitForResponse((response) =>
    response.url().endsWith('/api/admin/settings') && response.request().method() === 'PUT',
  );
  await page.getByRole('button', { name: 'Save Settings' }).click();
  expect((await saved).status()).toBe(200);
}

test.describe('Login Page Improvements', () => {
  test('login page shows version in footer', async ({ page }) => {
    await page.goto('/login');
    await page.waitForLoadState('networkidle');
    await expect(page.locator('a[href*="github.com/naiba/bonds"]')).toBeVisible({ timeout: 10000 });
  });

  test('login page shows register link by default', async ({ page }) => {
    await page.goto('/login');
    await page.waitForLoadState('networkidle');
    await expect(page.getByText('Create one')).toBeVisible({ timeout: 10000 });
  });
});

test.describe('Admin Features', () => {
  const adminEmail = E2E_ADMIN_EMAIL;

  test('first registered user is admin and can access User Management', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/users');
    await page.waitForLoadState('networkidle');
    await expect(page.getByText('User Management')).toBeVisible({ timeout: 10000 });
    await expect(page.getByRole('table').first()).toBeVisible({ timeout: 10000 });
  });

  test('admin menu is visible in user dropdown', async ({ page }) => {
    await loginUser(page, adminEmail!);

    await expect(page.locator('.ant-avatar')).toBeVisible({ timeout: 5000 });
    await page.locator('.ant-layout-header .ant-dropdown-trigger').hover();
    await expect(page.getByText('Administration')).toBeVisible({ timeout: 5000 });
  });

  test('admin users page shows current user email', async ({ page }) => {
    await loginUser(page, adminEmail);

    await page.goto('/admin/users');
    await page.waitForLoadState('networkidle');
    await expect(page.getByRole('table').first()).toBeVisible({ timeout: 10000 });
    await expect(page.getByRole('table').first().getByText(adminEmail)).toBeVisible({ timeout: 10000 });
  });

  test('non-admin should not see admin menu', async ({ page }) => {
    // Register a second user (not admin)
    const userEmail = `nonadmin-${Date.now()}@example.com`;
    await registerUser(page, userEmail);

    // Open user dropdown
    await page.locator('.ant-layout-header .ant-dropdown-trigger').hover();
    // "Administration" should NOT appear for non-admin
    await expect(page.getByText('Administration')).not.toBeVisible({ timeout: 3000 });
  });

  test('admin pages have tab navigation between Users and Settings', async ({ page }) => {
    await loginUser(page, adminEmail);

    await page.goto('/admin/users');
    await page.waitForLoadState('networkidle');
    await expect(page.getByText('User Management')).toBeVisible({ timeout: 10000 });

    const segmented = page.locator('.ant-segmented');
    await expect(segmented).toBeVisible({ timeout: 5000 });

    await segmented.getByText('Settings').click();
    await expect(page).toHaveURL(/\/admin\/settings/, { timeout: 10000 });
    await expect(page.getByText('System Settings')).toBeVisible({ timeout: 10000 });

    await page.locator('.ant-segmented').getByText('Users').click();
    await expect(page).toHaveURL(/\/admin\/users/, { timeout: 10000 });
    await expect(page.getByText('User Management')).toBeVisible({ timeout: 10000 });
  });

  test('admin settings page loads with form fields', async ({ page }) => {
    await loginUser(page, adminEmail);

    await page.goto('/admin/settings');
    await page.waitForLoadState('networkidle');
    await expect(page.getByText('System Settings')).toBeVisible({ timeout: 10000 });

    // "Application" and "Authentication" panels are expanded by default
    await expect(page.getByText('Password Authentication')).toBeVisible({ timeout: 5000 });
    await expect(page.getByText('User Registration')).toBeVisible({ timeout: 5000 });

    // Verify collapsed panel headers are visible (OAuth moved to separate admin tab)
    await expect(page.getByText('SMTP Email')).toBeVisible({ timeout: 5000 });
    await expect(page.getByText('WebAuthn')).toBeVisible({ timeout: 5000 });

    await expect(page.getByRole('button', { name: 'Save Settings' })).toBeVisible({ timeout: 5000 });
  });

  test('admin can configure and activate a structured geocoding provider', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/settings');
    await page.waitForLoadState('networkidle');

    await page.getByText('Geocoding', { exact: true }).click();
    await expect(page.getByText('Public Photon is a fair-use demo')).toBeVisible({ timeout: 10000 });
    await expect(page.locator('#providers_photon_base_url')).toHaveValue('https://photon.komoot.io');

    const geoapifyCard = page.locator('.ant-card-small').filter({ has: page.getByText('Geoapify', { exact: true }) });
    await geoapifyCard.locator('#providers_geoapify_api_key').fill('e2e-geoapify-key');
    await geoapifyCard.getByRole('button', { name: /Save provider/ }).click();
    await expect(page.getByText('Provider configuration saved')).toBeVisible({ timeout: 10000 });
    await expect(geoapifyCard.getByText('Ready', { exact: true })).toBeVisible({ timeout: 10000 });

    await page.locator('#active_provider').click();
    await page.locator('.ant-select-dropdown:visible .ant-select-item-option').filter({ hasText: 'Geoapify' }).click();
    await page.getByRole('button', { name: /Save active settings/ }).click();
    await expect(page.getByText('Active geocoding settings saved')).toBeVisible({ timeout: 10000 });

    await page.reload();
    await page.getByText('Geocoding', { exact: true }).click();
    const providerField = page
      .locator('#active_provider')
      .locator('xpath=ancestor::div[contains(concat(" ", normalize-space(@class), " "), " ant-form-item ")][1]');
    await expect(providerField).toContainText('Geoapify');
  });

  let secondUserEmail: string;

  test('admin can disable a user', async ({ page }) => {
    secondUserEmail = `user2-${Date.now()}@example.com`;
    await registerUser(page, secondUserEmail, 'Second', 'User');

    await loginUser(page, adminEmail);
    await page.goto('/admin/users');
    await page.waitForLoadState('networkidle');
    await expect(page.getByRole('table').first()).toBeVisible({ timeout: 10000 });

    const row = page.getByRole('row').filter({ hasText: secondUserEmail });
    await expect(row).toBeVisible({ timeout: 5000 });
    await expect(row.locator('.ant-tag').filter({ hasText: 'Active' })).toBeVisible({ timeout: 5000 });
    await row.getByRole('button', { name: 'Disable' }).click();
    await page.waitForLoadState('networkidle');

    await expect(row.locator('.ant-tag').filter({ hasText: 'Disabled' })).toBeVisible({ timeout: 10000 });
  });

  test('admin can re-enable a disabled user', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/users');
    await page.waitForLoadState('networkidle');
    await expect(page.getByRole('table').first()).toBeVisible({ timeout: 10000 });

    const row = page.getByRole('row').filter({ hasText: secondUserEmail });
    await expect(row.locator('.ant-tag').filter({ hasText: 'Disabled' })).toBeVisible({ timeout: 5000 });
    await row.getByRole('button', { name: 'Enable' }).click();
    await page.waitForLoadState('networkidle');

    await expect(row.locator('.ant-tag').filter({ hasText: 'Active' })).toBeVisible({ timeout: 10000 });
  });

  test('admin can promote a user to admin', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/users');
    await page.waitForLoadState('networkidle');
    await expect(page.getByRole('table').first()).toBeVisible({ timeout: 10000 });

    const row = page.getByRole('row').filter({ hasText: secondUserEmail });
    await expect(row.locator('.ant-tag').filter({ hasText: 'User' })).toBeVisible({ timeout: 5000 });
    await row.getByRole('button', { name: 'Set Admin' }).click();
    await page.waitForLoadState('networkidle');

    await expect(row.locator('.ant-tag').filter({ hasText: 'Admin' })).toBeVisible({ timeout: 10000 });
  });

  test('admin can remove admin role from a user', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/users');
    await page.waitForLoadState('networkidle');
    await expect(page.getByRole('table').first()).toBeVisible({ timeout: 10000 });

    const row = page.getByRole('row').filter({ hasText: secondUserEmail });
    await expect(row.locator('.ant-tag').filter({ hasText: 'Admin' })).toBeVisible({ timeout: 5000 });
    await row.getByRole('button', { name: 'Remove Admin' }).click();
    await page.waitForLoadState('networkidle');

    await expect(row.locator('.ant-tag').filter({ hasText: 'User' })).toBeVisible({ timeout: 10000 });
  });

  test('admin cannot see action buttons for own row', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/users');
    await page.waitForLoadState('networkidle');
    await expect(page.getByRole('table').first()).toBeVisible({ timeout: 10000 });

    const selfRow = page.getByRole('row').filter({ hasText: adminEmail });
    await expect(selfRow).toBeVisible({ timeout: 5000 });
    await expect(selfRow.getByRole('button', { name: 'Disable' })).not.toBeVisible();
    await expect(selfRow.getByRole('button', { name: 'Set Admin' })).not.toBeVisible();
  });

  test('admin can delete a user', async ({ page }) => {
    const throwawayEmail = `throwaway-${Date.now()}@example.com`;
    await registerUser(page, throwawayEmail, 'Throw', 'Away');

    await loginUser(page, adminEmail);
    await page.goto('/admin/users');
    await page.waitForLoadState('networkidle');
    await expect(page.getByRole('table').first()).toBeVisible({ timeout: 10000 });

    const row = page.getByRole('row').filter({ hasText: throwawayEmail });
    await expect(row).toBeVisible({ timeout: 5000 });

    await row.locator('button.ant-btn-dangerous').click();

    const popconfirm = page.locator('.ant-popconfirm');
    await expect(popconfirm).toBeVisible({ timeout: 5000 });
    await popconfirm.getByRole('button', { name: 'OK' }).click();
    await page.waitForLoadState('networkidle');

    await expect(page.getByRole('table').first().getByText(throwawayEmail)).not.toBeVisible({ timeout: 10000 });
  });

  test('admin can save and persist settings', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/settings');
    await page.waitForLoadState('networkidle');
    await expect(page.getByText('System Settings')).toBeVisible({ timeout: 10000 });

    const appNameInput = page.locator('#app\\.name');
    await expect(appNameInput).toBeVisible({ timeout: 5000 });

    await appNameInput.clear();
    await appNameInput.fill('Test Bonds App');

    await saveAdminSettings(page);

    await page.reload();
    await page.waitForLoadState('networkidle');
    await expect(page.getByText('System Settings')).toBeVisible({ timeout: 10000 });

    const reloadedInput = page.locator('#app\\.name');
    await expect(reloadedInput).toHaveValue('Test Bonds App', { timeout: 10000 });
  });

  test('admin settings SMTP password masking/preserve hint is visible and works', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/settings');
    await page.waitForLoadState('networkidle');

    // Click SMTP Email section to expand it
    await page.getByText('SMTP Email').click();

    const passwordInput = page.locator('#smtp\\.password');
    await expect(passwordInput).toBeVisible({ timeout: 5000 });

    // Ensure there's no hint when password is empty
    await expect(page.getByText('*** preserves existing password. Type a new value to replace it.')).not.toBeVisible();

    // Set a password
    await passwordInput.clear();
    await passwordInput.fill('my-secret-smtp-password');

    await saveAdminSettings(page);

    // Reload page to verify redaction and hint
    await page.reload();
    await page.waitForLoadState('networkidle');

    await page.getByText('SMTP Email').click();

    const reloadedPasswordInput = page.locator('#smtp\\.password');
    await expect(reloadedPasswordInput).toBeVisible({ timeout: 5000 });
    await expect(reloadedPasswordInput).toHaveValue('***', { timeout: 10000 });

    // Hint should now be visible
    await expect(page.getByText('*** preserves existing password. Type a new value to replace it.')).toBeVisible();

    // Type *** should preserve the password (verified backend, here we just verify UI still shows ***)
    await reloadedPasswordInput.clear();
    await reloadedPasswordInput.fill('***');

    await saveAdminSettings(page);

    await page.reload();
    await page.waitForLoadState('networkidle');
    await page.getByText('SMTP Email').click();

    const finalPasswordInput = page.locator('#smtp\\.password');
    await expect(finalPasswordInput).toHaveValue('***', { timeout: 10000 });
    await expect(page.getByText('*** preserves existing password. Type a new value to replace it.')).toBeVisible();
  });


  test('backups page loads with config', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/backups');
    await expect(page).toHaveURL(/\/admin\/backups/, { timeout: 10000 });
    await expect(page.getByRole('heading', { name: 'Backups' })).toBeVisible({ timeout: 10000 });
    await expect(page.getByRole('button', { name: /create backup/i })).toBeVisible({ timeout: 5000 });
    await expect(page.getByText('Configuration')).toBeVisible({ timeout: 5000 });
    await expect(page.getByText('Database', { exact: true })).toBeVisible({ timeout: 5000 });
  });

  test('admin can create and delete a backup', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/backups');
    await expect(page.getByRole('heading', { name: 'Backups' })).toBeVisible({ timeout: 10000 });

    const createResp = page.waitForResponse(
      (resp) => resp.url().includes('/admin/backups') && resp.request().method() === 'POST'
    );
    await page.getByRole('button', { name: /create backup/i }).click();
    const resp = await createResp;
    expect(resp.status()).toBeLessThan(400);
    await expect(page.locator('.ant-table-row').first()).toBeVisible({ timeout: 15000 });

    const firstRow = page.locator('.ant-table-row').first();
    await firstRow.locator('.anticon-delete').click();
    const deleteResp = page.waitForResponse(
      (resp) => resp.url().includes('/admin/backups') && resp.request().method() === 'DELETE'
    );
    await page.getByRole('tooltip').getByRole('button', { name: /ok|yes/i }).click();
    const delResp = await deleteResp;
    expect(delResp.status()).toBeLessThan(400);
    await expect(page.getByText('No backups yet')).toBeVisible({ timeout: 10000 });
  });

  test('OAuth providers page loads', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/oauth-providers');
    await expect(page).toHaveURL(/\/admin\/oauth-providers/, { timeout: 10000 });
    await expect(page.getByRole('heading', { name: 'OAuth Providers' })).toBeVisible({ timeout: 10000 });
    await expect(page.getByRole('button', { name: /add provider/i })).toBeVisible({ timeout: 5000 });
  });

  test('admin can create and delete an OAuth provider', async ({ page }) => {
    await loginUser(page, adminEmail);
    await page.goto('/admin/oauth-providers');
    await expect(page.getByRole('heading', { name: 'OAuth Providers' })).toBeVisible({ timeout: 10000 });

    await page.getByRole('button', { name: /add provider/i }).click();
    const modal = page.locator('.ant-modal').filter({ hasText: /add provider/i });
    await expect(modal).toBeVisible({ timeout: 5000 });
    await modal.locator('.ant-select').first().click();
    await page.locator('.ant-select-dropdown:visible .ant-select-item-option').filter({ hasText: /github/i }).click();
    await modal.getByPlaceholder('Client ID').fill('test-client-id-123');
    await modal.locator('input[type="password"]').fill('test-secret-456');

    const createResp = page.waitForResponse(
      (resp) => resp.url().includes('/oauth-providers') && resp.request().method() === 'POST'
    );
    await modal.getByRole('button', { name: /ok/i }).click();
    const resp = await createResp;
    expect(resp.status()).toBeLessThan(400);
    await expect(modal).not.toBeVisible({ timeout: 10000 });
    await expect(page.getByText('github').first()).toBeVisible({ timeout: 10000 });
    await expect(page.getByText('Active').first()).toBeVisible({ timeout: 10000 });

    const firstRow = page.locator('.ant-table-row').first();
    await firstRow.locator('.anticon-delete').click();
    const deleteResp = page.waitForResponse(
      (resp) => resp.url().includes('/oauth-providers') && resp.request().method() === 'DELETE'
    );
    await page.locator('.ant-popconfirm').getByRole('button', { name: /ok|yes/i }).click();
    const delResp = await deleteResp;
    expect(delResp.status()).toBeLessThan(400);
    await expect(page.locator('.ant-table-row')).not.toBeVisible({ timeout: 10000 });
  });

  test('non-admin user cannot access admin users page', async ({ page }) => {
    await loginUser(page, secondUserEmail, false);

    await page.goto('/admin/users');
    await page.waitForLoadState('networkidle');

    await expect(page.getByRole('table').first().getByText(adminEmail)).not.toBeVisible({ timeout: 10000 });
  });

  test('non-admin user cannot access admin settings page', async ({ page }) => {
    await loginUser(page, secondUserEmail, false);

    await page.goto('/admin/settings');
    await page.waitForLoadState('networkidle');

    await expect(page.locator('#app\\.name')).not.toBeVisible({ timeout: 10000 });
  });
});

test.describe('2FA QR Code', () => {
  test('2FA setup shows QR code after clicking enable', async ({ page }) => {
    const email = `twofa-${Date.now()}@example.com`;
    await registerUser(page, email);

    await page.goto('/settings/2fa');
    await page.waitForLoadState('networkidle');
    await expect(page.getByRole('heading', { name: /two-factor/i })).toBeVisible({ timeout: 10000 });

    await page.getByRole('button', { name: /enable/i }).click();

    // antd QRCode renders as canvas inside .ant-qrcode
    await expect(page.locator('.ant-qrcode').first()).toBeVisible({ timeout: 10000 });
  });
});
