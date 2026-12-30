import { test, expect } from '@playwright/test';
import { pickCalendarOption, selectBirthdateType } from './calendar-picker';

let counter = 0;

function uniqueEmail(prefix: string): string {
  return `${prefix}-${Date.now()}-${++counter}-${Math.random().toString(36).slice(2, 6)}@example.com`;
}

async function enableAlternativeCalendar(page: import('@playwright/test').Page) {
  await page.goto('/settings/preferences');
  await page.waitForLoadState('networkidle');
  const toggle = page
    .locator('.ant-form-item')
    .filter({ hasText: /alternative calendar/i })
    .locator('.ant-switch');
  const isChecked = await toggle.getAttribute('aria-checked');
  if (isChecked !== 'true') {
    await toggle.click();
  }
  // networkidle may already be satisfied before the form dispatches the PUT.
  const saved = page.waitForResponse((response) =>
    response.url().endsWith('/api/settings/preferences') && response.request().method() === 'PUT',
  );
  await page.getByRole('button', { name: /save/i }).click();
  const response = await saved;
  expect(response.status()).toBe(200);
  expect(await response.json()).toMatchObject({ data: { enable_alternative_calendar: true } });
}

async function setupContactPage(page: import('@playwright/test').Page) {
  const email = uniqueEmail('calendar');
  await page.goto('/register');
  await page.getByPlaceholder('First name').fill('Calendar');
  await page.getByPlaceholder('Last name').fill('Tester');
  await page.getByPlaceholder('Email').fill(email);
  await page.getByPlaceholder(/password/i).fill('password123');
  await page.getByRole('button', { name: /create account/i }).click();
  await expect(page).toHaveURL(/\/vaults/, { timeout: 15000 });

  await enableAlternativeCalendar(page);

  await page.goto('/vaults');
  await page.getByRole('button', { name: /new vault/i }).click();
  await page.getByPlaceholder(/e\.g\. family/i).fill('Cal Vault');
  await page.getByPlaceholder(/what is this vault/i).fill('Calendar testing');
  const createVaultResp = page.waitForResponse((resp) => resp.url().includes('/vaults') && resp.request().method() === 'POST' && resp.status() < 400);
  await page.getByRole('button', { name: /create vault/i }).click();
  await createVaultResp;
  await expect(page).toHaveURL(/\/vaults\/[a-f0-9-]{36}$/, { timeout: 10000 });
  await page.waitForLoadState('networkidle');

  // Issue #63: Dashboard 重写后 'View all contacts' 链接已移除，改用 URL 导航
  await page.goto(page.url().replace(/\/$/, '') + '/contacts');
  await expect(page).toHaveURL(/\/contacts/, { timeout: 5000 });

  await page.getByRole('button', { name: /add contact/i }).click();
  await page.getByPlaceholder('First name').fill('Lunar');
  await page.getByPlaceholder('Last name').fill('Test');
  const contactResp = page.waitForResponse((resp) => resp.url().includes('/contacts') && resp.request().method() === 'POST');
  await page.getByRole('button', { name: /create contact/i }).click();
  // Full-suite runs can make text rendering lag behind the create request; wait for the committed route change.
  const contactRespResult = await contactResp;
  expect(contactRespResult.status()).toBeLessThan(400);
  await expect(page).toHaveURL(/\/contacts\/[a-f0-9-]+$/, { timeout: 15000 });
  await expect(page.getByText('Lunar Test').first()).toBeVisible({
    timeout: 10000,
  });
}

async function navigateToContactTab(page: import('@playwright/test').Page, tabName: string, exact = false) {
  const section = page.getByRole('navigation', { name: 'Contact sections' }).getByRole('button', { name: tabName, exact });
  await expect(section).toBeVisible({ timeout: 10000 });
  await section.click();
  await page.waitForLoadState('networkidle');
}

test.describe('Calendar System', () => {
  test('should show calendar type switcher in important dates modal', async ({ page }) => {
    await setupContactPage(page);

    await navigateToContactTab(page, 'Profile and contact');
    const importantDatesCard = page.locator('.ant-card').filter({ hasText: 'Important Dates' });
    await importantDatesCard.getByRole('button', { name: /add/i }).click();

    await expect(page.getByText('Gregorian', { exact: true })).toBeVisible({
      timeout: 5000,
    });
    await expect(page.getByText('Chinese Lunar', { exact: true })).toBeVisible({
      timeout: 5000,
    });
  });

  test('should show calendar type switcher in reminders modal', async ({ page }) => {
    await setupContactPage(page);

    await navigateToContactTab(page, 'Notes and records', true);
    const remindersCard = page.locator('.ant-card').filter({ hasText: 'Reminders' });
    await remindersCard.getByRole('button', { name: /add/i }).click();

    await expect(page.getByText('Gregorian', { exact: true })).toBeVisible({
      timeout: 5000,
    });
    await expect(page.getByText('Chinese Lunar', { exact: true })).toBeVisible({
      timeout: 5000,
    });
  });

  test('keeps the leap month number visible in French', async ({ page }) => {
    await setupContactPage(page);
    await navigateToContactTab(page, 'Profile and contact');
    await page.getByRole('button', { name: 'language', exact: true }).click();
    await page.getByText('Français', { exact: true }).click();
    const dates = page.locator('.ant-card').filter({ hasText: 'Dates importantes' });
    await expect(dates).toBeVisible();
    await page.clock.setFixedTime(new Date('2025-08-08T12:00:00Z'));
    await dates.getByRole('button', { name: /Ajouter/i }).click();

    const modal = page.getByRole('dialog');
    await modal.getByText('Lunaire chinois', { exact: true }).click();
    const month = modal.locator('.ant-space-compact .ant-select').nth(1);
    const label = 'Mois intercalaire 6';
    await expect(month).toHaveText(label);
    const selected = month.locator('.ant-select-content');
    await expect(selected).toBeVisible();
    for (const width of [1280, 375]) {
      await page.setViewportSize({ width, height: 800 });
      await expect.poll(() => selected.evaluate(el =>
        el.scrollWidth <= el.clientWidth && el.scrollHeight <= el.clientHeight,
      )).toBe(true);
    }

    await month.click();
    const option = page.locator('.ant-select-dropdown:visible .ant-select-item-option-content').filter({ hasText: label });
    await expect(option).toBeVisible();
    expect(await option.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
  });

  test('should create an important date with lunar calendar', async ({ page }) => {
    await setupContactPage(page);

    await navigateToContactTab(page, 'Profile and contact');
    const importantDatesCard = page.locator('.ant-card').filter({ hasText: 'Important Dates' });
    await importantDatesCard.getByRole('button', { name: /add/i }).click();

    const modal = page.getByRole('dialog');
    await expect(modal).toBeVisible({ timeout: 5000 });

    const typeFormItem = modal.locator('.ant-form-item').filter({ hasText: /type/i });
    await typeFormItem.locator('.ant-select').click();
    await page.locator('.ant-select-dropdown').last().locator('.ant-select-item-option').first().click();
    await modal.locator('.ant-modal-header').click();

    await modal.getByRole('textbox').first().fill('Lunar Birthday');

    await page.getByText('Chinese Lunar', { exact: true }).click();

    const compactSelects = modal.locator('.ant-space-compact .ant-select');
    await expect(compactSelects).toHaveCount(3, { timeout: 5000 });

    await pickCalendarOption(page, compactSelects.nth(1), /^Lunar month 8$/);
    await modal.locator('.ant-modal-header').click();

    await modal.getByRole('button', { name: /ok/i }).click();

    await expect(modal).not.toBeVisible({ timeout: 15000 });
    await expect(importantDatesCard.getByText('Lunar Birthday')).toBeVisible({
      timeout: 10000,
    });
    await expect(importantDatesCard.locator('.ant-tag').filter({ hasText: 'lunar' })).toBeVisible({ timeout: 5000 });
  });

  test('should create a reminder with lunar calendar', async ({ page }) => {
    await setupContactPage(page);

    await navigateToContactTab(page, 'Notes and records', true);
    const remindersCard = page.locator('.ant-card').filter({ hasText: 'Reminders' });
    await remindersCard.getByRole('button', { name: /add/i }).click();

    const modal = page.getByRole('dialog');
    await expect(modal).toBeVisible({ timeout: 5000 });

    await modal.getByRole('textbox').first().fill('Lunar Reminder');

    await page.getByText('Chinese Lunar', { exact: true }).click();

    const compactSelects = modal.locator('.ant-space-compact .ant-select');
    await expect(compactSelects).toHaveCount(3, { timeout: 5000 });

    await pickCalendarOption(page, compactSelects.nth(1), /^Lunar month 8$/);
    await modal.locator('.ant-modal-header').click();

    const freqFormItem = modal.locator('.ant-form-item').filter({ hasText: /frequency/i });
    await freqFormItem.locator('.ant-select').click();
    await page
      .locator('.ant-select-dropdown')
      .last()
      .locator('.ant-select-item-option')
      .filter({ hasText: /yearly/i })
      .click();
    await modal.locator('.ant-modal-header').click();

    await modal.getByRole('button', { name: /ok/i }).click();

    await expect(modal).not.toBeVisible({ timeout: 10000 });
    await expect(remindersCard.getByText('Lunar Reminder')).toBeVisible({
      timeout: 5000,
    });
    await expect(remindersCard.locator('.ant-tag').filter({ hasText: 'lunar' })).toBeVisible({ timeout: 5000 });
  });
});

test.describe('Yearless lunar birthdays', () => {
  test.use({ timezoneId: 'America/Los_Angeles' });

  for (const example of [
    { month: 12, day: 15, label: 'Month & year', precision: 'month' },
    { month: -6, day: 30, label: 'Year only', precision: 'year' },
  ]) {
    test(`yearless lunar month ${example.month} needs explicit Gregorian ${example.precision} before saving`, async ({ page }) => {
      const errors: Error[] = [];
      page.on('pageerror', error => errors.push(error));
      await setupContactPage(page);
      await page.clock.setFixedTime(new Date('2026-04-10T12:00:00Z'));
      const contact = '/api' + new URL(page.url()).pathname;
      const date = await page.evaluate(async ({ contact, example }) => {
        const response = await fetch(contact + '/dates', {
          method: 'POST',
          headers: { Authorization: 'Bearer ' + localStorage.getItem('token'), 'Content-Type': 'application/json' },
          body: JSON.stringify({
            calendar_type: 'lunar', original_month: example.month, original_day: example.day,
            label: 'Family reunion', date_precision: 'month_day',
          }),
        });
        return (await response.json()).data;
      }, { contact, example });
      expect(date).toMatchObject({ original_month: example.month, original_day: example.day, year: null });
      const edit = async () => {
        await page.reload();
        await navigateToContactTab(page, 'Profile and contact');
        const dates = page.locator('.ant-card').filter({ hasText: 'Important Dates' });
        await dates.getByRole('button', { name: /edit/i }).click();
      };
      await edit();
      const modal = page.locator('.ant-modal:visible');
      const fields = modal.locator('.ant-space-compact .ant-select');
      const save = modal.getByRole('button', { name: /ok/i });
      let writes = 0;
      page.on('request', r => {
        if (r.url().endsWith(contact + '/dates/' + date.id) && r.method() === 'PUT') writes++;
      });
      await modal.getByText(example.label, { exact: true }).click();
      await save.click();
      await expect(modal.getByText('Required', { exact: true })).toBeVisible();
      expect(writes).toBe(0);
      await pickCalendarOption(page, fields.first(), /^2020$/);
      if (example.precision === 'month') {
        await save.click();
        await expect(modal.getByText('Required', { exact: true })).toBeVisible();
        expect(writes).toBe(0);
        await pickCalendarOption(page, fields.nth(1), /^March$/);
      }
      const saved = page.waitForResponse(r =>
        r.url().endsWith(contact + '/dates/' + date.id) && r.request().method() === 'PUT',
      );
      await save.click();
      const response = await saved;
      expect(response.status()).toBe(200);
      expect((await response.json()).data).toMatchObject({
        date_precision: example.precision, year: 2020,
        month: example.precision === 'month' ? 3 : null, day: null, original_month: null,
      });
      await expect(modal).toHaveCount(0);
      await edit();
      await expect(fields).toHaveText(example.precision === 'month' ? ['2020', 'March'] : ['2020']);
      expect(writes).toBe(1);
      expect(errors).toEqual([]);
    });
  }

  for (const precision of ['full', 'month_day']) {
    test(`leap month survives a birthday precision change to ${precision} and reload`, async ({ page }) => {
      const errors: Error[] = [];
      page.on('pageerror', error => errors.push(error));
      await setupContactPage(page);
      await page.clock.setFixedTime(new Date('2026-06-01T12:00:00Z'));
      const contact = '/api' + new URL(page.url()).pathname;
      const lunar = { calendar_type: 'lunar', original_month: -6, original_day: 15 };
      const created = await page.evaluate(async ({ contact, lunar }) => {
        const response = await fetch(contact + '/dates', {
          method: 'POST',
          headers: { Authorization: 'Bearer ' + localStorage.getItem('token'), 'Content-Type': 'application/json' },
          body: JSON.stringify({ ...lunar, label: 'Lunar birthday', date_precision: 'month_day', remind_me: true }),
        });
        return { status: response.status, date: (await response.json()).data };
      }, { contact, lunar });
      expect(created.status).toBe(201);
      expect(created.date).toMatchObject({ ...lunar, original_year: null, year: null, remind_me: true });

      await page.reload();
      await navigateToContactTab(page, 'Profile and contact');
      const dates = page.locator('.ant-card').filter({ hasText: 'Important Dates' });
      const modal = page.locator('.ant-modal:visible');
      const fields = modal.locator('.ant-space-compact .ant-select');
      await dates.getByRole('button', { name: /edit/i }).click();
      await expect(fields).toHaveText(['Leap month 6', '15']);
      await modal.getByText('Full date', { exact: true }).click();
      if (precision === 'full') {
        await modal.getByRole('button', { name: /ok/i }).click();
        await expect(modal.getByText('Select a year for the full date.')).toBeVisible();
        await fields.first().click();
        await fields.first().getByRole('combobox').fill('2025');
        await page.locator('.ant-select-dropdown:visible .ant-select-item-option').filter({ hasText: /^2025$/ }).click();
        await expect(fields.first()).toHaveText('2025');
      } else {
        await modal.getByText('Month & day', { exact: true }).click();
      }
      const saving = page.waitForResponse(r =>
        r.url().endsWith(contact + '/dates/' + created.date.id) && r.request().method() === 'PUT',
      );
      await modal.getByRole('button', { name: /ok/i }).click();
      const saved = await saving;
      expect(saved.status()).toBe(200);
      const expected = precision === 'full'
        ? { ...lunar, original_year: 2025, year: 2025, month: 8, day: 8 }
        : { ...lunar, original_year: null, year: null, month: created.date.month, day: created.date.day };
      const expectedDate = { ...expected, id: created.date.id, date_precision: precision, remind_me: true };
      expect((await saved.json()).data).toMatchObject(expectedDate);
      await expect(modal).toHaveCount(0);

      const reloaded = page.waitForResponse(r => r.url().endsWith(contact + '/dates') && r.request().method() === 'GET');
      await page.reload();
      await navigateToContactTab(page, 'Profile and contact');
      expect((await (await reloaded).json()).data).toMatchObject([expectedDate]);
      await expect(dates.getByText(/Leap month 6, day 15/)).toBeVisible();
      await dates.getByRole('button', { name: /edit/i }).click();
      const selection = precision === 'full' ? ['2025', 'Leap month 6', '15'] : ['Leap month 6', '15'];
      await expect(fields).toHaveText(selection);
      await modal.getByRole('button', { name: /cancel/i }).click();

      const linked = page.waitForResponse(r => r.url().endsWith(contact + '/reminders') && r.request().method() === 'GET');
      await navigateToContactTab(page, 'Notes and records', true);
      expect((await (await linked).json()).data).toMatchObject([{ ...expected, type: 'recurring_year' }]);
      const reminders = page.locator('.ant-card').filter({ hasText: 'Reminders' });
      await expect(reminders.getByText(/Leap month 6, day 15/)).toBeVisible();
      await reminders.getByRole('button', { name: /edit/i }).click();
      await expect(fields).toHaveText(selection);
      if (precision === 'month_day') {
        await modal.getByText('Full date', { exact: true }).click();
        await modal.getByRole('button', { name: /ok/i }).click();
        await expect(modal.getByText('Select a year for the full date.')).toBeVisible();
        await modal.getByText('Month & day', { exact: true }).click();
        await expect(fields).toHaveText(selection);
      }
      expect(errors).toEqual([]);
    });
  }

  for (const birthday of [
    { today: '2025-10-06', month: 8, name: 'Lunar month 8' },
    { today: '2025-08-08', month: -6, name: 'Leap month 6' },
  ]) {
    test(`${birthday.name}, day 15 survives editing its linked reminder next year`, async ({ page }) => {
      const pageErrors: Error[] = [];
      page.on('pageerror', error => pageErrors.push(error));
      await setupContactPage(page);
      await navigateToContactTab(page, 'Profile and contact');
      await page.clock.setFixedTime(new Date(birthday.today + 'T12:00:00Z'));
      const dates = page.locator('.ant-card').filter({ hasText: 'Important Dates' });
      await dates.getByRole('button', { name: /add/i }).click();
      const modal = page.locator('.ant-modal:visible');
      await expect(modal).toHaveCSS('transform', 'none');
      await selectBirthdateType(page, modal);
      await expect(modal.getByRole('switch')).toBeChecked();
      await modal.getByText('Chinese Lunar', { exact: true }).click();
      const fields = modal.locator('.ant-space-compact .ant-select');
      await expect(fields).toHaveText(['2025', birthday.name, '15']);
      await expect(page.locator('.ant-select-dropdown:visible')).toHaveCount(0);
      await modal.getByText('Month & day', { exact: true }).click();
      await expect(fields).toHaveText([birthday.name, '15']);
      await expect(modal.getByRole('switch')).toBeChecked();
      const creating = page.waitForResponse(r => r.url().endsWith('/dates') && r.request().method() === 'POST');
      await modal.getByRole('button', { name: /ok/i }).click();
      const created = await creating;
      expect(created.status()).toBe(201);
      const lunar = { calendar_type: 'lunar', original_month: birthday.month, original_day: 15 };
      const date = (await created.json()).data;
      expect(date).toMatchObject({ ...lunar, year: null, original_year: null, date_precision: 'month_day' });
      const label = birthday.name + ', day 15';
      await expect(dates.getByText(label, { exact: true })).toBeVisible();

      // 2026 has no leap June. Both editors must still offer the saved month.
      await page.clock.setFixedTime(new Date('2026-06-01T12:00:00Z'));
      await page.reload();
      await navigateToContactTab(page, 'Profile and contact');
      await dates.getByRole('button', { name: /edit/i }).click();
      await expect(fields).toHaveText([birthday.name, '15']);
      await modal.getByRole('button', { name: /cancel/i }).click();
      await navigateToContactTab(page, 'Notes and records', true);
      const reminders = page.locator('.ant-card').filter({ hasText: 'Reminders' });
      await expect(reminders.getByText(label, { exact: true })).toBeVisible();
      await reminders.getByRole('button', { name: /edit/i }).click();
      await expect(fields).toHaveText([birthday.name, '15']);
      const saving = page.waitForResponse(r => r.url().includes('/reminders/') && r.request().method() === 'PUT');
      await modal.getByRole('button', { name: /ok/i }).click();
      const saved = await saving;
      expect(saved.status()).toBe(200);
      expect(saved.request().postDataJSON()).toMatchObject(lunar);
      expect((await saved.json()).data).toMatchObject({
        ...lunar, year: null, original_year: null, month: date.month, day: date.day,
      });
      await page.reload();
      await navigateToContactTab(page, 'Notes and records', true);
      await expect(reminders.getByText(label, { exact: true })).toBeVisible();

      await page.goto(page.url().split('/contacts/')[0] + '/reports');
      const overview = page.locator('.ant-card').filter({ hasText: 'Important Dates Overview' });
      const row = overview.getByRole('row').filter({ hasText: 'Birthdate' });
      await expect(row.getByText(label, { exact: true })).toBeVisible();
      expect(pageErrors).toEqual([]);
    });
  }
});

test('upcoming reminders exclude expired items before taking five', async ({ page }) => {
  const errors: Error[] = [];
  page.on('pageerror', error => errors.push(error));
  await setupContactPage(page);
  const contact = new URL(page.url()).pathname;
  const vault = contact.split('/contacts/')[0];
  const statuses = await page.evaluate(async path => {
    const year = new Date().getUTCFullYear();
    const results = [];
    for (let day = 1; day <= 6; day++) {
      const response = await fetch('/api' + path + '/reminders', {
        method: 'POST',
        headers: { Authorization: 'Bearer ' + localStorage.getItem('token'), 'Content-Type': 'application/json' },
        body: JSON.stringify({
          label: day === 6 ? 'Future visit' : 'Expired visit ' + day,
          type: 'one_time', year: day === 6 ? year + 1 : year - 1, month: 6, day,
        }),
      });
      results.push(response.status);
    }
    return results;
  }, contact);
  expect(statuses).toEqual([201, 201, 201, 201, 201, 201]);
  await page.goto(vault);
  const widget = page.getByText('Upcoming Reminders', { exact: true }).locator('xpath=ancestor::div[2]');
  await expect(widget.getByText(/Future visit/)).toBeVisible();
  await expect(widget.getByText(/Expired visit/)).toHaveCount(0);
  await page.goto(vault + '/reminders');
  await expect(page.getByRole('row').filter({ hasText: 'Expired visit' })).toHaveCount(5);
  await expect(page.getByRole('row').filter({ hasText: 'Future visit' })).toHaveCount(1);
  expect(errors).toEqual([]);
});

test('upcoming reminders use the projected day of a leap birthday', async ({ page }) => {
  await setupContactPage(page);
  const vault = new URL(page.url()).pathname.split('/contacts/')[0];
  // Fix the projection year independently of the browser and server clocks.
  await page.route('**/api' + vault + '/reminders', route => route.fulfill({
    json: {
      success: true,
      data: [{
        id: 1, label: 'Leap birthday', type: 'recurring_year',
        year: 2000, month: 2, day: 29, next_occurrence: '2027-02-28',
      }],
    },
  }));
  await page.goto(vault);
  const widget = page.getByText('Upcoming Reminders', { exact: true }).locator('xpath=ancestor::div[2]');
  await expect(widget.getByText('Leap birthday')).toBeVisible();
  await expect(widget.getByText('Feb 28', { exact: true })).toBeVisible();
  await expect(widget.getByText('Feb 29', { exact: true })).toHaveCount(0);
});

test('upcoming lunar reminders show the actual day while the list keeps the original anniversary', async ({ page }) => {
  const errors: Error[] = [];
  page.on('pageerror', error => errors.push(error));
  await setupContactPage(page);
  const vault = new URL(page.url()).pathname.split('/contacts/')[0];
  // In 2027 the third lunar month has 29 days and there is no leap sixth month.
  const lunar = { type: 'recurring_year', calendar_type: 'lunar' };
  await page.route('**/api' + vault + '/reminders', route => route.fulfill({
    json: {
      success: true,
      data: [
        { ...lunar, id: 1, label: 'Short month', original_month: 3, original_day: 30, next_occurrence: '2027-05-05' },
        { ...lunar, id: 2, label: 'Leap month', original_month: -6, original_day: 15, next_occurrence: '2027-07-18' },
      ],
    },
  }));
  await page.goto(vault);
  const widget = page.getByText('Upcoming Reminders', { exact: true }).locator('xpath=ancestor::div[2]');
  await expect(widget.getByText('Leap month')).toBeVisible();
  await expect.soft(widget.getByText('Short month').locator('..')).toContainText('May 5 (Lunar month 3, day 29)');
  await expect.soft(widget.getByText('Leap month').locator('..')).toContainText('Jul 18 (Lunar month 6, day 15)');
  await page.goto(vault + '/reminders');
  await expect(page.getByRole('row').filter({ hasText: 'Short month' })).toContainText('Lunar month 3, day 30');
  await expect(page.getByRole('row').filter({ hasText: 'Leap month' })).toContainText('Leap month 6, day 15');
  expect(errors).toEqual([]);
});

for (const sample of [
  { year: 1582, month: 10, day: 10, original_month: 9, original_day: 14 },
  { year: 2000, month: 3, day: 5, original_month: 1, original_day: 31 },
]) {
  test(`profile edit preserves a legacy lunar birthday from ${sample.year}`, async ({ page }) => {
    const errors: Error[] = [];
    page.on('pageerror', error => errors.push(error));
    await setupContactPage(page);
    const path = '/api' + new URL(page.url()).pathname;
    const headers = { Authorization: 'Bearer ' + await page.evaluate(() => localStorage.getItem('token')) };
    const types = await page.request.get(path.split('/contacts/')[0] + '/settings/dateTypes', { headers });
    expect(types.status()).toBe(200);
    const birthday = (await types.json()).data.find((type: { internal_type: string }) => type.internal_type === 'birthdate');
    const created = await page.request.post(path + '/dates', {
      headers,
      data: {
        label: 'Birthday', contact_important_date_type_id: birthday.id,
        year: sample.year, month: sample.month, day: sample.day, date_precision: 'full',
      },
    });
    expect(created.status()).toBe(201);
    const inserted = (await created.json()).data;
    // PostgreSQL stores microseconds. Check the insert at database precision,
    // then compare the complete stored rows verbatim across the profile edit.
    const storedTimestamp = (value: string) => process.env.DB_DRIVER === 'postgres'
      ? value.replace(/(\.\d{6})\d+Z$/, '$1Z').replace(/(\.\d*?)0+Z$/, '$1Z').replace(/\.Z$/, 'Z')
      : value;
    const beforeEdit = await page.request.get(path + '/dates', { headers });
    expect(beforeEdit.status()).toBe(200);
    const stored = (await beforeEdit.json()).data;
    expect(stored).toEqual([{
      ...inserted,
      created_at: storedTimestamp(inserted.created_at),
      updated_at: storedTimestamp(inserted.updated_at),
    }]);
    const [saved] = stored;
    // Simulate only the old GET response. Profile and correction requests
    // must reach the server, which no longer creates these legacy rows.
    const legacy = { ...saved, ...sample, calendar_type: 'lunar', original_year: null };
    let detailReads = 0;
    await page.route(path, async route => {
      if (route.request().method() !== 'GET') return route.continue();
      detailReads++;
      const response = await route.fetch();
      expect(response.status()).toBe(200);
      const json = await response.json();
      json.data.important_dates = [legacy];
      json.data.birthdate = legacy;
      return route.fulfill({ response, json });
    });
    await page.route(path + '/dates', route =>
      route.request().method() === 'GET'
        ? route.fulfill({ json: { success: true, data: [legacy] } })
        : route.continue(),
    );
    await page.reload();
    await navigateToContactTab(page, 'Profile and contact');
    const dates = page.locator('.ant-card').filter({ hasText: 'Important Dates' });
    await expect(dates.getByRole('heading', { name: /^Birthday/ })).toBeVisible();
    if (sample.original_day === 31) {
      await expect(dates).not.toContainText(/\d+ years? old/);
      await expect(dates).not.toContainText('2000');
    }

    await page.getByRole('button', { name: 'Edit' }).first().click();
    const modal = page.locator('.ant-modal:visible');
    await expect(modal.getByText('Edit Contact')).toBeVisible();
    await modal.locator('#first_name').fill('Renamed');
    const beforeSave = detailReads;
    const [response] = await Promise.all([
      page.waitForResponse(response =>
        response.url().endsWith(path) && response.request().method() === 'PUT',
      ),
      modal.getByRole('button', { name: 'Save' }).click(),
      expect(modal).toBeHidden(),
    ]);
    expect(response.status()).toBe(200);
    expect(detailReads - beforeSave).toBe(1);
    expect(response.request().postDataJSON().important_date_changes).toEqual({ create: [], update: [], delete: [] });
    await page.reload();
    await expect(page.getByText('Renamed Test', { exact: true }).first()).toBeVisible();
    const reloaded = await page.request.get(path + '/dates', { headers });
    expect((await reloaded.json()).data).toEqual([saved]);

    await navigateToContactTab(page, 'Profile and contact');
    await dates.getByRole('button', { name: /edit/i }).click();
    const fields = modal.locator('.ant-space-compact .ant-select');
    if (sample.original_day === 31) {
      await expect(fields).toHaveText(['Lunar month 1', '31']);
      await modal.getByRole('button', { name: /ok/i }).click();
      await expect(modal.getByText('Select a valid lunar month and day.')).toBeVisible();
      await pickCalendarOption(page, fields.last(), /^30$/);
      await page.unroute(path);
      await page.unroute(path + '/dates');
      const corrected = page.waitForResponse(response =>
        response.url().endsWith(path + '/dates/' + saved.id) && response.request().method() === 'PUT',
      );
      await modal.getByRole('button', { name: /ok/i }).click();
      const result = await corrected;
      expect(result.status()).toBe(200);
      expect((await result.json()).data).toMatchObject({
        id: saved.id, date_precision: 'month_day', original_month: 1, original_day: 30, year: null,
      });
      await expect(dates.getByText('Lunar month 1, day 30', { exact: true })).toBeVisible();
    } else {
      await expect(fields.last()).toHaveText('14');
      await modal.getByRole('button', { name: /ok/i }).click();
      await expect(modal.getByText('Select a year for the full date.')).toBeVisible();
    }
    expect(errors).toEqual([]);
  });
}

test('switching calendars preserves a birthday at the upper limit', async ({ page }) => {
  const errors: Error[] = [];
  page.on('pageerror', error => errors.push(error));
  await setupContactPage(page);
  await page.clock.setFixedTime(new Date('2026-02-17T12:00:00Z'));
  const path = '/api' + new URL(page.url()).pathname;
  const headers = { Authorization: 'Bearer ' + await page.evaluate(() => localStorage.getItem('token')) };
  const types = await page.request.get(path.split('/contacts/')[0] + '/settings/dateTypes', { headers });
  expect(types.status()).toBe(200);
  const birthday = (await types.json()).data.find((type: { internal_type: string }) => type.internal_type === 'birthdate');
  const created = await page.request.post(path + '/dates', {
    headers,
    data: {
      label: 'Birthdate', contact_important_date_type_id: birthday.id, date_precision: 'full',
      calendar_type: 'lunar', original_year: 2026, original_month: 1, original_day: 1,
    },
  });
  expect(created.status()).toBe(201);
  const saved = (await created.json()).data;
  const date = { year: 2026, month: 2, day: 17 };
  expect(saved).toMatchObject({ ...date, calendar_type: 'lunar' });
  await page.reload();
  await navigateToContactTab(page, 'Profile and contact');
  await page.getByRole('button', { name: 'Edit' }).first().click();
  const modal = page.locator('.ant-modal:visible');
  const birthdayField = modal.locator('.ant-form-item').filter({ hasText: 'Birthdate' }).filter({ hasText: 'Gregorian' }).last();
  await expect(birthdayField).toContainText('2026-02-17');
  await birthdayField.getByText('Gregorian', { exact: true }).click();
  const fields = birthdayField.locator('.ant-space-compact .ant-select');
  await expect(fields).toHaveText(['2026', 'February', '17']);
  for (const [index, last] of [[1, 'February'], [2, '17']] as const) {
    await fields.nth(index).click();
    const options = page.locator('.ant-select-dropdown:visible').getByRole('option');
    await expect(options.last()).toHaveText(last);
    await page.keyboard.press('Escape');
  }
  const [response] = await Promise.all([
    page.waitForResponse(response => response.url().endsWith(path) && response.request().method() === 'PUT'),
    modal.getByRole('button', { name: 'Save' }).click(),
    expect(modal).toBeHidden(),
  ]);
  expect(response.status()).toBe(200);
  const expected = { ...date, calendar_type: 'gregorian' };
  expect(response.request().postDataJSON().important_date_changes.update[0].important_date).toMatchObject(expected);
  const reloaded = await page.request.get(path + '/dates', { headers });
  expect(reloaded.status()).toBe(200);
  expect((await reloaded.json()).data).toMatchObject([{ ...expected, id: saved.id }]);
  await page.reload();
  await navigateToContactTab(page, 'Profile and contact');
  await page.getByRole('button', { name: 'Edit' }).first().click();
  await expect(fields).toHaveText(['2026', 'February', '17']);
  expect(errors).toEqual([]);
});

test('a yearless December birthday keeps its month when adding only a year', async ({ page }) => {
  const errors: Error[] = [];
  page.on('pageerror', error => errors.push(error));
  await setupContactPage(page);
  await page.clock.setFixedTime(new Date('2026-06-01T12:00:00Z'));
  const path = '/api' + new URL(page.url()).pathname;
  const headers = { Authorization: 'Bearer ' + await page.evaluate(() => localStorage.getItem('token')) };
  const types = await page.request.get(path.split('/contacts/')[0] + '/settings/dateTypes', { headers });
  const birthday = (await types.json()).data.find((type: { internal_type: string }) => type.internal_type === 'birthdate');
  const created = await page.request.post(path + '/dates', {
    headers,
    data: {
      label: 'Birthdate', contact_important_date_type_id: birthday.id, date_precision: 'month_day',
      calendar_type: 'gregorian', month: 12, day: 15,
    },
  });
  expect(created.status()).toBe(201);
  const { id } = (await created.json()).data;
  const edit = async () => {
    await page.reload();
    await navigateToContactTab(page, 'Profile and contact');
    await page.getByRole('button', { name: 'Edit' }).first().click();
  };
  await edit();
  const modal = page.locator('.ant-modal:visible');
  const field = modal.locator('.ant-form-item').filter({ hasText: 'Birthdate' }).filter({ hasText: 'Month & year' }).last();
  const fields = field.locator('.ant-space-compact .ant-select');
  await expect(fields).toHaveText(['December', '15']);
  let writes = 0;
  page.on('request', request => {
    if (request.method() === 'PUT' && request.url().endsWith(path)) writes++;
  });
  await field.getByText('Month & year', { exact: true }).click();
  await expect(fields).toHaveText(['Year', 'December']);
  await modal.getByRole('button', { name: 'Save' }).click();
  await expect(modal.getByText(/complete the label and date/i)).toBeVisible();
  expect(writes).toBe(0);
  await pickCalendarOption(page, fields.first(), /^2020$/);
  await expect(fields).toHaveText(['2020', 'December']);
  const saved = page.waitForResponse(r => r.url().endsWith(path) && r.request().method() === 'PUT');
  await modal.getByRole('button', { name: 'Save' }).click();
  const response = await saved;
  expect(response.status()).toBe(200);
  const expected = { date_precision: 'month', year: 2020, month: 12 };
  expect(response.request().postDataJSON().important_date_changes.update[0].important_date).toMatchObject(expected);
  const reloaded = await page.request.get(path + '/dates', { headers });
  expect((await reloaded.json()).data).toMatchObject([{ ...expected, id, day: null }]);
  await edit();
  await expect(fields).toHaveText(['2020', 'December']);
  expect(writes).toBe(1);
  expect(errors).toEqual([]);
});
