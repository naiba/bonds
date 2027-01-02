import { test, expect } from "@playwright/test";

let counter = 0;

function uniqueEmail(prefix: string): string {
  return `${prefix}-${Date.now()}-${++counter}-${Math.random().toString(36).slice(2, 6)}@example.com`;
}

async function setupVault(
  page: import("@playwright/test").Page,
  prefix: string,
) {
  const email = uniqueEmail(prefix);
  await page.goto("/register");
  await page.getByPlaceholder("First name").fill("Summary");
  await page.getByPlaceholder("Last name").fill("Tester");
  await page.getByPlaceholder("Email").fill(email);
  await page.getByPlaceholder(/password/i).fill("password123");
  await page.getByRole("button", { name: /create account/i }).click();
  await expect(page).toHaveURL(/\/vaults/, { timeout: 15000 });

  await page.getByRole("button", { name: /new vault/i }).click();
  await page.getByPlaceholder(/e\.g\. family/i).fill("Summary Vault");
  await page
    .getByPlaceholder(/what is this vault/i)
    .fill("For summary testing");
  await page.getByRole("button", { name: /create vault/i }).click();
  await expect(page).toHaveURL(/\/vaults\/[a-f0-9-]{36}$/, { timeout: 20000 });
  await page.waitForLoadState("networkidle");
  await expect(
    page.getByRole("heading", { name: "Summary Vault" }),
  ).toBeVisible({ timeout: 10000 });
}

async function goToContacts(page: import("@playwright/test").Page) {
  // Issue #63: Dashboard 重写后 'View all contacts' 链接已移除，改用 URL 导航
  await page.goto(page.url().replace(/\/$/, "") + "/contacts");
  await expect(page).toHaveURL(/\/contacts/, { timeout: 5000 });
}

async function createContact(
  page: import("@playwright/test").Page,
  firstName: string,
  lastName: string,
) {
  await page.getByRole("button", { name: /add contact/i }).click();
  await page.getByPlaceholder("First name").fill(firstName);
  await page.getByPlaceholder("Last name").fill(lastName);
  await page.getByRole("button", { name: /create contact/i }).click();
  await expect(page).toHaveURL(/\/contacts\/[a-f0-9-]+$/, { timeout: 10000 });
  await expect(page.getByText(`${firstName} ${lastName}`).first()).toBeVisible({
    timeout: 10000,
  });
}

async function navigateToTab(
  page: import("@playwright/test").Page,
  tabName: string,
  exact = false,
) {
  const section = page
    .getByRole("navigation", { name: "Contact sections" })
    .getByRole("button", { name: tabName, exact });
  await expect(section).toBeVisible({ timeout: 10000 });
  await section.click();
  await page.waitForLoadState("networkidle");
}

test.describe("Contact Summary Card", () => {
  test("structured vCard name stays editable across a birthday import", async ({
    page,
  }, info) => {
    await setupVault(page, "structured-name");
    const contacts = new URL(page.url()).pathname + "/contacts";
    const headers = {
      Authorization:
        "Bearer " + (await page.evaluate(() => localStorage.getItem("token"))),
    };
    const card = [
      "BEGIN:VCARD",
      "VERSION:2.1",
      "N:;;Rose;Dr;II",
      "FN:Dr Rose II",
      "NOTE;ENCODING=QUOTED-PRINTABLE:Read=",
      "BEGIN:VCARD",
      "BDAY:19920411",
      "END:VCARD",
      "",
    ].join("\r\n");
    const response = await page.request.post("/api" + contacts + "/import", {
      headers,
      multipart: {
        file: {
          name: "structured-name.vcf",
          mimeType: "text/vcard",
          buffer: Buffer.from(card),
        },
      },
    });
    expect(response.status()).toBe(201);
    const imported = (await response.json()).data;
    expect(imported).toMatchObject({ imported_count: 1, skipped_count: 0 });
    const labelResponse = await page.request.post(
      "/api" + new URL(page.url()).pathname + "/settings/labels",
      { headers, data: { name: "Gardeners" } },
    );
    expect(labelResponse.ok()).toBe(true);
    const label = (await labelResponse.json()).data;
    const path = contacts + "/" + imported.contacts[0].id;
    await page.goto(path);
    const title = page.getByRole("heading", { name: "Dr Rose II", exact: true, level: 2 });
    await expect(title).toBeVisible();
    await title.screenshot({ path: info.outputPath("structured-name.png") });
    await page
      .getByRole("button", { name: "edit Edit", exact: true })
      .first()
      .click();
    const dialog = page.getByRole("dialog", { name: "Edit Contact" });
    await expect(dialog.locator("#first_name")).toHaveValue("");
    await expect(dialog.locator("#middle_name")).toHaveValue("Rose");
    await dialog.locator("#suffix").fill("III");
    const saved = page.waitForResponse(
      (r) => r.url().endsWith("/api" + path) && r.request().method() === "PUT",
    );
    await dialog.getByRole("button", { name: /^Save$/ }).click();
    expect((await saved).status()).toBe(200);
    await expect(dialog).toBeHidden();
    await page.reload();
    await expect(
      page.getByRole("heading", { name: "Dr Rose III", exact: true, level: 2 }),
    ).toBeVisible();
    const exported = await page.request.get("/api" + path + "/vcard", { headers });
    expect(exported.status()).toBe(200);
    const lines = (await exported.text()).split("\r\n");
    expect(lines).toEqual(
      expect.arrayContaining(["FN:Dr Rose III", "N:;;Rose;Dr;III", "BDAY:1992-04-11"]),
    );

    // A successful profile update can be followed by a failed label POST.
    // Retrying that label must not require a given name or a second PUT.
    const profileStatuses: number[] = [];
    page.on("response", (result) => {
      if (
        result.url().endsWith("/api" + path) &&
        result.request().method() === "PUT"
      )
        profileStatuses.push(result.status());
    });
    let attempts = 0;
    await page.route("**/api" + path + "/labels", async (route) => {
      if (route.request().method() !== "POST") return route.continue();
      expect(route.request().postDataJSON()).toEqual({ label_id: label.id });
      if (++attempts === 1)
        return route.fulfill({
          status: 503,
          json: { success: false, error: { message: "Label unavailable" } },
        });
      return route.continue();
    });
    await page
      .getByRole("button", { name: "edit Edit", exact: true })
      .first()
      .click();
    await dialog.locator("#suffix").fill("IV");
    const labels = dialog.locator(".ant-select").filter({
      has: page.locator("#label_ids"),
    });
    await labels.click();
    const menu = page.locator(".ant-select-dropdown:visible");
    await expect(menu).toHaveCSS("transform", "none");
    await menu.getByText("Gardeners", { exact: true }).click();
    await expect(labels).toContainText("Gardeners");
    await dialog.locator("#suffix").click();
    const save = dialog.getByRole("button", { name: /^Save$/ });
    await save.click();
    await expect(page.getByText("Label unavailable")).toBeVisible();
    await expect(dialog.locator("#first_name")).toHaveValue("");
    await expect(dialog.locator("#suffix")).toHaveValue("IV");
    await expect(save).not.toHaveClass(/ant-btn-loading/);
    await save.click();
    await expect(dialog).toBeHidden();
    expect(profileStatuses).toEqual([200]);
    expect(attempts).toBe(2);
    await page.reload();
    const updated = page.getByRole("heading", { name: "Dr Rose IV", level: 2 });
    await expect(updated).toBeVisible();
    const assigned = await page.request.get("/api" + path + "/labels", { headers });
    expect((await assigned.json()).data).toMatchObject([{ label_id: label.id }]);
    const savedCard = await page.request.get("/api" + path + "/vcard", { headers });
    expect((await savedCard.text()).split("\r\n")).toEqual(
      expect.arrayContaining(["FN:Dr Rose IV", "N:;;Rose;Dr;IV", "BDAY:1992-04-11"]),
    );
    await updated.screenshot({ path: info.outputPath("structured-name-retry.png") });
    expect(await page.pageErrors()).toEqual([]);
  });

  test("vCard dial links preserve the entire telephone subscriber", async ({
    page,
  }, info) => {
    await setupVault(page, "dialing");
    const contacts = new URL(page.url()).pathname + "/contacts";
    const headers = {
      Authorization:
        "Bearer " + (await page.evaluate(() => localStorage.getItem("token"))),
    };
    const numbers = [
      [
        "*#06#;phone-context=example.com",
        "*%2306%23;phone-context=example.com",
      ],
      [
        "##21#;PHONE-CONTEXT=+1-202;flag=%23",
        "%23%2321%23;PHONE-CONTEXT=+1-202;flag=%23",
      ],
      [
        "+123;isub=desk?west%2F2;label=A%20B%3Bext%3D9",
        "+123;isub=desk%3Fwest%2F2;label=A%20B%3Bext%3D9",
      ],
      ["+12025550123;ext=45", "+12025550123;ext=45"],
    ];
    const card = [
      "BEGIN:VCARD",
      "VERSION:4.0",
      "FN:Garden Desk",
      ...numbers.map(([value]) => "TEL;VALUE=uri:tel:" + value),
      "TEL;VALUE=text:+1 202 555 0100",
      "TEL;VALUE=text:TeL:+12025550195",
      "END:VCARD",
      "",
    ].join("\r\n");
    const response = await page.request.post("/api" + contacts + "/import", {
      headers,
      multipart: {
        file: {
          name: "garden.vcf",
          mimeType: "text/vcard",
          buffer: Buffer.from(card),
        },
      },
    });
    expect(response.status()).toBe(201);
    const imported = (await response.json()).data;
    expect(imported).toMatchObject({ imported_count: 1, skipped_count: 0 });
    const path = contacts + "/" + imported.contacts[0].id;
    const stored = await page.request.get(
      "/api" + path + "/contactInformation",
      { headers },
    );
    expect(stored.ok()).toBe(true);
    const expected = [
      ...numbers,
      ["+1 202 555 0100", "+12025550100"],
      ["TeL:+12025550195", "+12025550195"],
    ];
    expect(
      (await stored.json()).data
        .map((row: { data: string }) => row.data)
        .sort(),
    ).toEqual(expected.map(([value]) => value).sort());
    await page.goto(path);
    await navigateToTab(page, "Summary", true);
    const phones = page.getByTestId("summary-contact-info");
    await expect(phones.locator('a[href^="tel:"]')).toHaveCount(
      expected.length,
    );
    await phones.screenshot({ path: info.outputPath("phone-links.png") });
    for (const [display, subscriber] of expected) {
      const link = phones.getByRole("link", { name: display, exact: true });
      await expect(link).toBeVisible();
      // A correct-looking href can still leave the dial string in a URL fragment.
      const parts = await link.evaluate((node: HTMLAnchorElement) => ({
        href: node.href,
        path: node.pathname,
        search: node.search,
        hash: node.hash,
      }));
      expect.soft(parts).toEqual({
        href: "tel:" + subscriber,
        path: subscriber,
        search: "",
        hash: "",
      });
    }
    expect(await page.pageErrors()).toEqual([]);
  });

  test("empty summary card should be hidden in read mode", async ({ page }) => {
    await setupVault(page, "summary-visible");
    await goToContacts(page);
    await createContact(page, "SummaryVis", "User");

    const summaryCard = page.locator('[data-testid="contact-summary-card"]');
    await expect(summaryCard).not.toBeVisible({ timeout: 10000 });
  });

  test("summary card should show labels after adding one", async ({ page }) => {
    await setupVault(page, "summary-labels");
    const vaultUrl = page.url();

    // First create a label in vault settings
    await page.goto(vaultUrl + "/settings");
    await expect(page.locator(".ant-tabs")).toBeVisible({ timeout: 10000 });
    await page.getByRole("tab", { name: "Labels" }).click();
    await page.waitForLoadState("networkidle");

    const nameInput = page.getByPlaceholder("Name");
    await expect(nameInput).toBeVisible({ timeout: 10000 });
    for (const labelName of ["unused-label", "summary-label"]) {
      await nameInput.fill(labelName);
      const labelResponse = page.waitForResponse(
        (resp) =>
          resp.url().includes("/labels") && resp.request().method() === "POST",
      );
      await page.getByRole("button", { name: "Add" }).click();
      await labelResponse;
    }
    await page.waitForLoadState("networkidle");

    // Create contact and add the label
    await page.goto(vaultUrl);
    await page.waitForLoadState("networkidle");
    await goToContacts(page);
    await createContact(page, "LabelSum", "User");

    await page.getByRole("button", { name: "Edit" }).first().click();
    const modal = page.getByRole("dialog", { name: "Edit Contact" });
    await expect(modal).toBeVisible({ timeout: 5000 });
    await modal.getByRole("combobox", { name: "Labels" }).click();
    const labelOptions = page.locator(
      ".ant-select-dropdown:visible .ant-select-item-option",
    );
    await expect(labelOptions).toHaveText(["summary-label", "unused-label"]);
    await labelOptions.filter({ hasText: "summary-label" }).click();

    const updateResp = page.waitForResponse(
      (resp) =>
        /\/contacts\/[^/]+$/.test(new URL(resp.url()).pathname) &&
        resp.request().method() === "PUT",
    );
    const addResp = page.waitForResponse(
      (resp) =>
        /\/contacts\/[^/]+\/labels$/.test(new URL(resp.url()).pathname) &&
        resp.request().method() === "POST",
    );
    await modal.getByRole("button", { name: /save/i }).click();
    await Promise.all([updateResp, addResp]);
    await page.waitForLoadState("networkidle");

    // Now verify the summary card shows the label
    await navigateToTab(page, "Summary", true);
    const summaryCard = page.locator('[data-testid="contact-summary-card"]');
    await expect(summaryCard).toBeVisible({ timeout: 10000 });
    const labelTag = summaryCard
      .locator('[data-testid="summary-labels"] .ant-tag')
      .filter({ hasText: "summary-label" });
    await expect(labelTag).toBeVisible({ timeout: 10000 });

    // Clicking the label deep-links into the contacts list filtered by it
    await labelTag.click();
    await expect(page).toHaveURL(/label=\d+/, { timeout: 10000 });
    await expect(page.getByText("LabelSum User").first()).toBeVisible({
      timeout: 10000,
    });
  });

  test("summary card should show contact info (email/phone) after adding", async ({
    page,
  }) => {
    await setupVault(page, "summary-cinfo");
    await goToContacts(page);
    await createContact(page, "CInfoSum", "User");

    // Navigate to the "Contact information" tab where ContactInfo module lives
    // (seed data assigns contact_information to the 'contact' slug page)
    await navigateToTab(page, "Profile and contact");

    // Use .ant-card-head-title to precisely match the module card header,
    // avoiding false matches with the summary card or other elements
    const infoCard = page.locator(".ant-card").filter({
      has: page.locator(".ant-card-head-title", {
        hasText: "Contact Information",
      }),
    });
    await expect(infoCard).toBeVisible({ timeout: 10000 });
    // ContactInfo module opens its editor in a modal.
    await infoCard.getByRole("button", { name: /add/i }).click();
    const infoModal = page.locator(".ant-modal:visible");
    await expect(infoModal).toBeVisible({ timeout: 5000 });

    const emailType = infoModal.locator(".ant-select").first();
    const emailCombo = emailType.getByRole("combobox");
    await emailCombo.fill("Email");
    await expect(
      page.locator(
        '.ant-select-dropdown:visible .ant-select-item-option[title="Email address"]',
      ),
    ).toBeVisible();
    await emailCombo.press("Enter");
    await expect(
      emailType.locator(".ant-select-content.ant-select-content-has-value"),
    ).toContainText(/email/i);

    const valueInput = infoModal.getByPlaceholder(/value/i);
    await expect(valueInput).toBeVisible({ timeout: 5000 });
    await valueInput.fill("summary@example.com");

    const createResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/contactInformation") &&
        resp.request().method() === "POST",
    );
    await infoModal.getByRole("button", { name: /save/i }).click();
    await createResp;
    await page.waitForLoadState("networkidle");

    // Now add a phone number
    await infoCard.getByRole("button", { name: /add/i }).click();
    const phoneModal = page.locator(".ant-modal:visible");
    await expect(phoneModal).toBeVisible({ timeout: 5000 });
    const valueInput2 = phoneModal.getByPlaceholder(/value/i);
    await expect(valueInput2).toBeVisible({ timeout: 5000 });
    // Switch type to phone
    const phoneType = phoneModal.locator(".ant-select").first();
    const phoneCombo = phoneType.getByRole("combobox");
    await phoneCombo.fill("Phone");
    await expect(
      page.locator(
        '.ant-select-dropdown:visible .ant-select-item-option[title="Phone"]',
      ),
    ).toBeVisible();
    await phoneCombo.press("Enter");
    await expect(
      phoneType.locator(".ant-select-content.ant-select-content-has-value"),
    ).toHaveText("Phone");
    await valueInput2.fill("+1-555-0123");

    const createResp2 = page.waitForResponse(
      (resp) =>
        resp.url().includes("/contactInformation") &&
        resp.request().method() === "POST",
    );
    await phoneModal.getByRole("button", { name: /save/i }).click();
    await createResp2;
    await page.waitForLoadState("networkidle");

    // Now check summary card shows the contact info
    await navigateToTab(page, "Summary", true);
    const summaryCard = page.locator('[data-testid="contact-summary-card"]');
    await expect(summaryCard).toBeVisible({ timeout: 10000 });
    await expect(summaryCard.getByText("summary@example.com")).toBeVisible({
      timeout: 10000,
    });
    await expect(summaryCard.getByText("+1-555-0123")).toBeVisible({
      timeout: 10000,
    });
  });

  test("summary card should show address after adding", async ({ page }) => {
    await setupVault(page, "summary-addr");
    await goToContacts(page);
    await createContact(page, "AddrSum", "User");

    // Navigate to the "Contact information" tab where Addresses module lives
    // (seed data assigns addresses to the 'contact' slug page)
    await navigateToTab(page, "Profile and contact");

    // Use .ant-card-head-title to precisely match the module card header,
    // avoiding false matches with the summary card or other elements
    const addrCard = page.locator(".ant-card").filter({
      has: page.locator(".ant-card-head-title", { hasText: "Addresses" }),
    });
    await expect(addrCard).toBeVisible({ timeout: 10000 });
    await addrCard.getByRole("button", { name: /add/i }).click();

    const modal = page.locator(".ant-modal").filter({ hasText: /address/i });
    await expect(modal).toBeVisible({ timeout: 5000 });
    // Address modal uses label-based inputs (no placeholders), use getByLabel
    await modal.getByLabel(/Address Line 1/i).fill("123 Main St");
    await modal.getByLabel(/City/i).fill("San Francisco");
    await modal.getByLabel(/Country/i).fill("US");

    const createResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/addresses") && resp.request().method() === "POST",
    );
    // Address modal uses onOk, so submit button is 'OK' not 'Save'
    await modal.getByRole("button", { name: /ok/i }).click();
    await createResp;
    await page.waitForLoadState("networkidle");

    // Check summary card shows the address
    await navigateToTab(page, "Summary", true);
    const summaryCard = page.locator('[data-testid="contact-summary-card"]');
    await expect(summaryCard).toBeVisible({ timeout: 10000 });
    await expect(summaryCard.getByText(/123 Main St/)).toBeVisible({
      timeout: 10000,
    });
    await expect(summaryCard.getByText(/San Francisco/)).toBeVisible({
      timeout: 10000,
    });
  });

  test("summary card should show religion after setting it", async ({
    page,
  }) => {
    await setupVault(page, "summary-religion");
    await goToContacts(page);
    await createContact(page, "ReligionSum", "User");

    // Navigate to "Contact information" tab where ExtraInfoModule lives
    await navigateToTab(page, "Profile and contact");

    // Use h5 title to precisely match the module card, not the summary card
    const religionCard = page.locator(".ant-card").filter({
      has: page.locator("h5", { hasText: "Religion" }),
    });
    await expect(religionCard).toBeVisible({ timeout: 10000 });

    await religionCard.getByRole("button", { name: /edit/i }).click();

    const modal = page.locator(".ant-modal").filter({
      has: page.locator(".ant-modal-title", { hasText: "Religion" }),
    });
    await expect(modal).toBeVisible({ timeout: 5000 });
    await modal.locator(".ant-select").click();
    // Select any religion from the seed data
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .first()
      .click();

    const saveResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/religion") && resp.request().method() === "PUT",
    );
    await modal.getByRole("button", { name: /save/i }).click();
    await saveResp;
    await page.waitForLoadState("networkidle");

    // Summary card should show the religion name
    await navigateToTab(page, "Summary", true);
    const summaryCard = page.locator('[data-testid="contact-summary-card"]');
    await expect(summaryCard).toBeVisible({ timeout: 10000 });
    // The religion should appear somewhere in the summary (from seed data)
    // We just verify the religion section is no longer showing "Not set"
    await expect(
      summaryCard.locator('[data-testid="summary-religion"]'),
    ).toBeVisible({ timeout: 10000 });
    // The religion section should have actual text (not empty)
    const religionText = await summaryCard
      .locator('[data-testid="summary-religion"]')
      .textContent();
    expect(religionText).toBeTruthy();
    expect(religionText!.trim().length).toBeGreaterThan(0);
  });

  test("summary card should show job info after adding a job", async ({
    page,
  }) => {
    await setupVault(page, "summary-job");
    const vaultUrl = page.url();

    // First create a company in vault settings
    await page.goto(vaultUrl + "/settings");
    await expect(page.locator(".ant-tabs")).toBeVisible({ timeout: 10000 });
    await page.getByRole("tab", { name: /companies/i }).click();
    await page.waitForLoadState("networkidle");

    // Wait for Companies tab to render before clicking Add
    await expect(
      page.getByRole("button", { name: /add company/i }).first(),
    ).toBeVisible({ timeout: 15000 });
    await page
      .getByRole("button", { name: /add company/i })
      .first()
      .click();
    const companyModal = page.locator(".ant-modal");
    await expect(companyModal).toBeVisible({ timeout: 5000 });
    await companyModal.locator("input#name").fill("Acme Corp");
    const companyResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/companies") && resp.request().method() === "POST",
    );
    await companyModal.getByRole("button", { name: /ok/i }).click();
    await companyResp;
    await page.waitForLoadState("networkidle");

    // Now create a contact and add a job
    await page.goto(vaultUrl);
    await page.waitForLoadState("networkidle");
    await goToContacts(page);
    await createContact(page, "JobSum", "User");

    // Navigate to "Contact information" tab where ExtraInfoModule shows jobs
    await navigateToTab(page, "Profile and contact");

    // Use h5 title to precisely match the module card, not the summary card
    const jobCard = page.locator(".ant-card").filter({
      has: page.locator("h5", { hasText: "Job Information" }),
    });
    await expect(jobCard).toBeVisible({ timeout: 10000 });
    await jobCard.getByRole("button", { name: /add job/i }).click();

    const jobModal = page.locator(".ant-modal").filter({
      has: page.locator(".ant-modal-title", { hasText: "Add Job" }),
    });
    await expect(jobModal).toBeVisible({ timeout: 5000 });
    await jobModal.locator(".ant-select").first().click();
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .filter({ hasText: "Acme Corp" })
      .click();

    // Fill position using label
    await jobModal.getByLabel("Position").fill("Software Engineer");
    const jobResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/jobs") && resp.request().method() === "POST",
    );
    await jobModal.getByRole("button", { name: /save/i }).click();
    await jobResp;
    await page.waitForLoadState("networkidle");

    // Summary card should show the job
    await navigateToTab(page, "Summary", true);
    const summaryCard = page.locator('[data-testid="contact-summary-card"]');
    await expect(summaryCard).toBeVisible({ timeout: 10000 });
    await expect(summaryCard.getByText(/Acme Corp/)).toBeVisible({
      timeout: 10000,
    });
    await expect(summaryCard.getByText(/Software Engineer/)).toBeVisible({
      timeout: 10000,
    });
  });

  test("summary card should show family relationships", async ({ page }) => {
    await setupVault(page, "summary-family");
    await goToContacts(page);

    // Create two contacts
    await createContact(page, "ParentSum", "User");
    const parentUrl = page.url();

    // Go back to create a second contact
    await page.getByText(/back/i).click();
    await page.waitForLoadState("networkidle");
    await createContact(page, "ChildSum", "User");

    // Navigate to "Social" tab where RelationshipsModule lives
    await navigateToTab(page, "Social");

    const socialSection = page.getByRole("region", {
      name: "Social",
      exact: true,
    });
    const relCard = socialSection
      .locator(".ant-card")
      .filter({ has: page.getByText("Relationships", { exact: true }) })
      .first();
    await expect(relCard).toBeVisible({ timeout: 10000 });
    await relCard.getByRole("button", { name: /add/i }).click();

    const modal = page
      .locator(".ant-modal")
      .filter({ hasText: /relationship/i });
    await expect(modal).toBeVisible({ timeout: 5000 });

    // Select the related contact (ParentSum User)
    const contactSelect = modal.locator(".ant-select").first();
    await contactSelect.click();
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .filter({ hasText: "ParentSum" })
      .click();
    // Dismiss dropdown
    await modal.locator(".ant-modal-header").click();

    // Wait for first dropdown to close, then select a relationship type
    await page.waitForTimeout(300);
    const typeSelect = modal.locator(".ant-select").nth(1);
    await typeSelect.click();
    await page.waitForTimeout(200);
    // Type to filter — pick 'parent' from seed data
    await typeSelect.locator("input").fill("parent");
    await page.waitForTimeout(500);
    await page
      .locator(".ant-select-dropdown:visible")
      .getByTitle("parent", { exact: true })
      .click();

    const createResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/relationships") &&
        resp.request().method() === "POST",
    );
    await modal.getByRole("button", { name: /ok/i }).click();
    await createResp;
    await page.waitForLoadState("networkidle");

    // Now go to the parent contact and verify the summary card shows the relationship
    await page.goto(parentUrl);
    await page.waitForLoadState("networkidle");

    await navigateToTab(page, "Summary", true);
    const summaryCard = page.locator('[data-testid="contact-summary-card"]');
    await expect(summaryCard).toBeVisible({ timeout: 10000 });
    // Should show the relationship (ChildSum User) in the relationships section.
    // Scope to the family/relationships block.
    const relationshipSection = summaryCard.locator(
      '[data-testid="summary-family"], [data-testid="summary-relationships"]',
    );
    await expect(relationshipSection.getByText(/ChildSum/).first()).toBeVisible(
      { timeout: 10000 },
    );
  });

  test("summary shows clickable groups and relationship network remains a visible default tab", async ({
    page,
  }) => {
    await setupVault(page, "summary-groups");
    const vaultUrl = page.url();

    // Create a group on the dedicated groups page
    await page.goto(vaultUrl + "/groups");
    await page.waitForLoadState("networkidle");
    await page
      .getByRole("button", { name: /new group/i })
      .first()
      .click();
    const groupModal = page
      .locator(".ant-modal")
      .filter({ hasText: /new group/i });
    await expect(groupModal).toBeVisible({ timeout: 5000 });
    await groupModal.locator("input#name").fill("summary-group");
    const groupResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/groups") && resp.request().method() === "POST",
    );
    await groupModal.getByRole("button", { name: /ok/i }).click();
    await groupResp;
    await expect(
      page.locator(".ant-list").getByText("summary-group"),
    ).toBeVisible({ timeout: 15000 });

    // Create a contact and add it to the group
    await page.goto(vaultUrl);
    await page.waitForLoadState("networkidle");
    await goToContacts(page);
    await createContact(page, "GroupSum", "User");

    await navigateToTab(page, "Social");
    await page.waitForTimeout(1000);
    const groupsCard = page
      .locator(".ant-card")
      .filter({ has: page.locator("h5", { hasText: "Groups" }) });
    await expect(groupsCard).toBeVisible({ timeout: 15000 });
    await groupsCard.getByRole("button", { name: /add/i }).click();
    const addGroupModal = page.locator(".ant-modal:visible");
    await expect(addGroupModal).toBeVisible({ timeout: 5000 });
    await addGroupModal.locator(".ant-select").click();
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .filter({ hasText: "summary-group" })
      .click();
    const addResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/groups") && resp.request().method() === "POST",
    );
    await addGroupModal.getByRole("button", { name: /save/i }).click();
    await addResp;
    await page.waitForLoadState("networkidle");

    await navigateToTab(page, "Summary", true);
    const summaryCard = page.locator('[data-testid="contact-summary-card"]');
    await expect(summaryCard).toBeVisible({ timeout: 10000 });

    await navigateToTab(page, "Relationship network", true);
    await expect(
      page
        .getByRole("region", { name: "Relationship network", exact: true })
        .locator("svg"),
    ).toBeVisible({ timeout: 10000 });
    await navigateToTab(page, "Summary", true);

    // Group tag is clickable and deep-links into the filtered contacts list
    const groupTag = summaryCard
      .locator('[data-testid="summary-groups"] .ant-tag')
      .filter({ hasText: "summary-group" });
    await expect(groupTag).toBeVisible({ timeout: 10000 });
    await groupTag.click();
    await expect(page).toHaveURL(/group=\d+/, { timeout: 10000 });
    await expect(page.getByText("GroupSum User").first()).toBeVisible({
      timeout: 10000,
    });
  });
});
