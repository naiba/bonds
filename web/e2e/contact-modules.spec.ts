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
  await page.getByPlaceholder("First name").fill("Module");
  await page.getByPlaceholder("Last name").fill("Tester");
  await page.getByPlaceholder("Email").fill(email);
  await page.getByPlaceholder(/password/i).fill("password123");
  await page.getByRole("button", { name: /create account/i }).click();
  await expect(page).toHaveURL(/\/vaults/, { timeout: 15000 });

  await page.getByRole("button", { name: /new vault/i }).click();
  await page.getByPlaceholder(/e\.g\. family/i).fill("Module Vault");
  await page.getByPlaceholder(/what is this vault/i).fill("For module testing");
  await page.getByRole("button", { name: /create vault/i }).click();
  await expect(page).toHaveURL(/\/vaults\/[a-f0-9-]{36}$/, { timeout: 20000 });
  await page.waitForLoadState("networkidle");
  await expect(page.getByRole("heading", { name: "Module Vault" })).toBeVisible(
    { timeout: 10000 },
  );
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

test.describe("Contact Modules - Notes", () => {
  test("should create a note", async ({ page }) => {
    await setupVault(page, "note-create");
    await goToContacts(page);
    await createContact(page, "NoteTest", "User");

    await navigateToTab(page, "Notes and records", true);

    const notesCard = page.locator(".ant-card").filter({ hasText: /^Notes/ });
    await expect(notesCard).toBeVisible({ timeout: 10000 });
    await notesCard.getByRole("button", { name: /add/i }).click();
    const noteModal = page
      .locator(".ant-modal")
      .filter({ hasText: /add note/i });
    await expect(noteModal).toBeVisible({ timeout: 5000 });

    await noteModal.getByPlaceholder(/title/i).fill("Test Note Title");
    await noteModal
      .getByRole("textbox", { name: /write your note/i })
      .pressSequentially("This is a test note body");

    const responsePromise = page.waitForResponse(
      (resp) =>
        resp.url().includes("/notes") && resp.request().method() === "POST",
    );
    await noteModal.getByRole("button", { name: /save/i }).click();
    const resp = await responsePromise;
    expect(resp.status()).toBeLessThan(400);

    await expect(notesCard.getByText("Test Note Title")).toBeVisible({
      timeout: 10000,
    });
  });

  test("creates and edits a body-only note without inventing a title", async ({
    page,
  }) => {
    await setupVault(page, "note-untitled");
    await goToContacts(page);
    await createContact(page, "Quick", "Fact");
    await navigateToTab(page, "Notes and records", true);

    const notesCard = page.locator(".ant-card").filter({ hasText: /^Notes/ });
    await notesCard.getByRole("button", { name: /add/i }).click();
    const modal = page.locator(".ant-modal").filter({ hasText: /add note/i });
    await expect(modal.getByPlaceholder("Title (optional)")).toBeEmpty();
    await expect(modal.getByRole("button", { name: /save/i })).toBeDisabled();
    await modal
      .getByRole("textbox", { name: /write your note/i })
      .pressSequentially("Favorite tea is oolong", { delay: 80 });

    const creation = page.waitForResponse(
      (resp) =>
        resp.url().includes("/notes") && resp.request().method() === "POST",
    );
    await modal.getByRole("button", { name: /save/i }).click();
    const created = await creation;
    expect(created.status()).toBe(201);
    const createdNote = (await created.json()).data;
    expect(createdNote.title).toBe("");
    expect(createdNote.body.trim()).toBe("Favorite tea is oolong");

    const item = notesCard
      .locator(".ant-list-item")
      .filter({ hasText: "Favorite tea is oolong" });
    await expect(item).toBeVisible();
    await expect(item.locator(".ant-list-item-meta-title")).toHaveCount(0);
    await item.getByRole("button", { name: "More actions" }).click();
    await page.getByRole("menuitem", { name: /open full editor/i }).click();
    const editModal = page
      .locator(".ant-modal")
      .filter({ hasText: /edit note/i });
    await expect(editModal.getByPlaceholder("Title (optional)")).toBeEmpty();
    const update = page.waitForResponse(
      (resp) =>
        resp.url().includes("/notes/") && resp.request().method() === "PUT",
    );
    await editModal.getByRole("button", { name: /update/i }).click();
    const updated = await update;
    expect(updated.status()).toBe(200);
    expect((await updated.json()).data.title).toBe("");
    await expect(item).toBeVisible();
    await editModal.waitFor({ state: "hidden" });

    // 点在首个单词 "Favorite" 内（左侧 30px），段落中心可能落在文字右侧空白处。
    await item
      .getByText("Favorite tea is oolong")
      .click({ position: { x: 30, y: 8 } });
    await expect(page.locator(".ant-modal-wrap:visible")).toHaveCount(0);
    // 改写后正文不再包含 oolong，item 的文本过滤会失配，所以在卡片范围定位编辑框。
    const inlineEditor = notesCard.getByRole("textbox", {
      name: "Edit note text",
    });
    await expect(inlineEditor).toBeFocused();
    // 光标落在点击的单词里，不会跳到末尾。
    const caret = await inlineEditor.evaluate(
      (element: HTMLTextAreaElement) => element.selectionStart,
    );
    expect(caret).toBeGreaterThan(0);
    expect(caret).toBeLessThan("Favorite".length);
    await expect(inlineEditor).toHaveValue(/^Favorite tea is oolong\s*$/);
    await inlineEditor.fill("Favorite tea is green tea");
    const inlineUpdate = page.waitForResponse(
      (resp) =>
        resp.url().includes("/notes/") && resp.request().method() === "PUT",
    );
    await inlineEditor.press("Control+Enter");
    const inlineUpdated = await inlineUpdate;
    expect(inlineUpdated.status()).toBe(200);
    const inlineNote = (await inlineUpdated.json()).data;
    expect(inlineNote.title).toBe("");
    expect(inlineNote.body).toBe("Favorite tea is green tea");
    await expect(
      notesCard.getByText("Favorite tea is green tea"),
    ).toBeVisible();
    await expect(inlineEditor).toHaveCount(0);
  });

  // Issue #330: in a real browser the continuation goes through the editing
  // commands, so Ctrl+Z also undoes the inserted marker.
  test("continues Markdown lists in the inline editor", async ({ page }) => {
    await setupVault(page, "note-list-continuation");
    await goToContacts(page);
    await createContact(page, "List", "Writer");
    await navigateToTab(page, "Notes and records", true);

    const notesCard = page.locator(".ant-card").filter({ hasText: /^Notes/ });
    await notesCard.getByRole("button", { name: /add/i }).click();
    const modal = page.locator(".ant-modal").filter({ hasText: /add note/i });
    await modal
      .getByRole("textbox", { name: /write your note/i })
      .pressSequentially("Shopping list", { delay: 50 });
    const creation = page.waitForResponse(
      (resp) =>
        resp.url().includes("/notes") && resp.request().method() === "POST",
    );
    await modal.getByRole("button", { name: /save/i }).click();
    expect((await creation).status()).toBe(201);
    await modal.waitFor({ state: "hidden" });

    await notesCard.getByText("Shopping list").click();
    const inlineEditor = notesCard.getByRole("textbox", {
      name: "Edit note text",
    });
    await expect(inlineEditor).toBeFocused();
    await inlineEditor.fill("Shopping list");
    await inlineEditor.press("Control+End");
    await page.keyboard.press("Enter");
    await page.keyboard.type("- milk");
    await page.keyboard.press("Enter");
    await page.keyboard.type("eggs");
    await page.keyboard.press("Enter");
    await expect(inlineEditor).toHaveValue("Shopping list\n- milk\n- eggs\n- ");

    await page.keyboard.press("Control+z");
    await expect(inlineEditor).toHaveValue("Shopping list\n- milk\n- eggs");

    await page.keyboard.press("Enter");
    await page.keyboard.press("Enter");
    await expect(inlineEditor).toHaveValue("Shopping list\n- milk\n- eggs\n");
    await page.keyboard.type("done");

    const update = page.waitForResponse(
      (resp) =>
        resp.url().includes("/notes/") && resp.request().method() === "PUT",
    );
    await inlineEditor.press("Control+Enter");
    const updated = await update;
    expect(updated.status()).toBe(200);
    expect((await updated.json()).data.body).toBe(
      "Shopping list\n- milk\n- eggs\ndone",
    );
  });

  // Issue #331: the order is stored on the server and survives a reload.
  test("moves notes up and down", async ({ page }) => {
    await setupVault(page, "note-move");
    await goToContacts(page);
    await createContact(page, "Order", "Keeper");
    await navigateToTab(page, "Notes and records", true);

    const notesCard = page.locator(".ant-card").filter({ hasText: /^Notes/ });
    for (const title of ["Older note", "Newer note"]) {
      await notesCard.getByRole("button", { name: /add/i }).click();
      const modal = page.locator(".ant-modal").filter({ hasText: /add note/i });
      await modal.getByPlaceholder("Title (optional)").fill(title);
      await modal
        .getByRole("textbox", { name: /write your note/i })
        .pressSequentially(`${title} body`, { delay: 30 });
      const creation = page.waitForResponse(
        (resp) =>
          resp.url().includes("/notes") && resp.request().method() === "POST",
      );
      await modal.getByRole("button", { name: /save/i }).click();
      expect((await creation).status()).toBe(201);
      await modal.waitFor({ state: "hidden" });
    }

    const titles = notesCard.locator(".ant-list-item-meta-title");
    await expect(titles).toHaveText(["Newer note", "Older note"]);

    const older = notesCard
      .locator(".ant-list-item")
      .filter({ hasText: "Older note" });
    await older.getByRole("button", { name: "More actions" }).click();
    await expect(
      page.getByRole("menuitem", { name: "Move down" }),
    ).toHaveCount(0);
    const move = page.waitForResponse(
      (resp) =>
        resp.url().includes("/move") && resp.request().method() === "POST",
    );
    await page.getByRole("menuitem", { name: "Move up" }).click();
    expect((await move).status()).toBe(200);
    await expect(titles).toHaveText(["Older note", "Newer note"]);

    await page.reload();
    await navigateToTab(page, "Notes and records", true);
    await expect(titles).toHaveText(["Older note", "Newer note"]);
  });

  test("should delete a note", async ({ page }) => {
    await setupVault(page, "note-delete");
    await goToContacts(page);
    await createContact(page, "NoteDelTest", "User");

    await navigateToTab(page, "Notes and records", true);

    const notesCard = page.locator(".ant-card").filter({ hasText: /^Notes/ });
    await expect(notesCard).toBeVisible({ timeout: 10000 });

    await notesCard.getByRole("button", { name: /add/i }).click();
    const noteModal = page
      .locator(".ant-modal")
      .filter({ hasText: /add note/i });
    await expect(noteModal).toBeVisible({ timeout: 5000 });
    await noteModal.getByPlaceholder(/title/i).fill("Delete Me");
    await noteModal
      .getByRole("textbox", { name: /write your note/i })
      .pressSequentially("Note to delete");

    const createResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/notes") && resp.request().method() === "POST",
    );
    await noteModal.getByRole("button", { name: /save/i }).click();
    await createResp;

    await expect(notesCard.getByText("Delete Me")).toBeVisible({
      timeout: 10000,
    });

    await notesCard
      .getByRole("button", { name: "More actions" })
      .first()
      .click();
    await page.getByRole("menuitem", { name: /delete$/i }).click();
    await page
      .locator(".ant-modal-confirm")
      .getByRole("button", { name: "Delete" })
      .click();

    await expect(notesCard.getByText("Delete Me")).not.toBeVisible({
      timeout: 10000,
    });
  });
});

test.describe("Contact Modules - Tasks", () => {
  test("should create and toggle a task", async ({ page }) => {
    await setupVault(page, "task-create");
    await goToContacts(page);
    await createContact(page, "TaskTest", "User");

    await navigateToTab(page, "Notes and records", true);

    const tasksCard = page.locator(".ant-card").filter({ hasText: /^Tasks/ });
    await expect(tasksCard).toBeVisible({ timeout: 10000 });

    await tasksCard.getByRole("button", { name: /add/i }).click();

    const input = tasksCard.getByPlaceholder(/task/i);
    await expect(input).toBeVisible({ timeout: 5000 });
    await input.fill("Buy groceries");

    const responsePromise = page.waitForResponse(
      (resp) =>
        resp.url().includes("/tasks") && resp.request().method() === "POST",
    );
    await tasksCard
      .getByRole("button", { name: /save|add|ok/i })
      .first()
      .click();
    const resp = await responsePromise;
    expect(resp.status()).toBeLessThan(400);

    await expect(tasksCard.getByText("Buy groceries")).toBeVisible({
      timeout: 10000,
    });

    const toggleResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/toggle") && resp.request().method() === "PUT",
    );
    await tasksCard.locator(".ant-checkbox").first().click();
    await toggleResp;
  });
});

test.describe("Contact Modules - Reminders", () => {
  test("should create a reminder", async ({ page }) => {
    await setupVault(page, "reminder");
    await goToContacts(page);
    await createContact(page, "ReminderTest", "User");

    await navigateToTab(page, "Notes and records", true);

    const remindersCard = page
      .locator(".ant-card")
      .filter({ hasText: /Reminders/ });
    await expect(remindersCard).toBeVisible({ timeout: 10000 });
    await remindersCard.getByRole("button", { name: /add/i }).click();

    const modal = page.locator(".ant-modal").filter({ hasText: /reminder/i });
    await expect(modal).toBeVisible({ timeout: 5000 });

    await modal.getByLabel(/label/i).fill("Birthday reminder");

    await modal.getByText("Month & day", { exact: true }).click();

    const compactSelects = modal.locator(".ant-space-compact .ant-select");
    await expect(compactSelects).toHaveCount(2, { timeout: 5000 });

    await compactSelects.nth(0).click();
    await page
      .locator(".ant-select-dropdown")
      .last()
      .locator(".ant-select-item-option")
      .first()
      .click();
    await modal.locator(".ant-modal-header").click();

    await compactSelects.nth(1).click();
    await page
      .locator(".ant-select-dropdown")
      .last()
      .locator(".ant-select-item-option")
      .first()
      .click();
    await modal.locator(".ant-modal-header").click();

    const freqFormItem = modal
      .locator(".ant-form-item")
      .filter({ hasText: /frequency/i });
    await freqFormItem.locator(".ant-select").click();
    await page
      .locator(".ant-select-dropdown")
      .last()
      .locator(".ant-select-item-option")
      .filter({ hasText: /yearly/i })
      .click();
    await modal.locator(".ant-modal-header").click();

    const responsePromise = page.waitForResponse(
      (resp) =>
        resp.url().includes("/reminders") && resp.request().method() === "POST",
    );
    await page.locator(".ant-modal-footer .ant-btn-primary").click();
    const resp = await responsePromise;
    expect(resp.status()).toBeLessThan(400);

    await expect(remindersCard.getByText("Birthday reminder")).toBeVisible({
      timeout: 10000,
    });
  });
});

test.describe("Contact Modules - Addresses", () => {
  test("should create an address", async ({ page }) => {
    await setupVault(page, "address");
    await goToContacts(page);
    await createContact(page, "AddressTest", "User");
    await navigateToTab(page, "Profile and contact");

    const addressCard = page
      .locator(".ant-card")
      .filter({ hasText: /Addresses/ });
    await expect(addressCard).toBeVisible({ timeout: 10000 });
    await addressCard.getByRole("button", { name: /add/i }).click();

    const modal = page.locator(".ant-modal");
    await expect(modal).toBeVisible({ timeout: 5000 });
    await modal.getByLabel(/address line 1/i).fill("123 Main St");
    await modal.getByLabel(/city/i).fill("San Francisco");
    await modal.getByLabel(/country/i).fill("USA");
    const responsePromise = page.waitForResponse(
      (resp) =>
        resp.url().includes("/addresses") && resp.request().method() === "POST",
    );
    await modal.getByRole("button", { name: /ok/i }).click();
    const resp = await responsePromise;
    expect(resp.status()).toBeLessThan(400);
  });

  test("should add and delete an address", async ({ page }) => {
    await setupVault(page, "addr-del");
    await goToContacts(page);
    await createContact(page, "AddrDelTest", "User");

    await navigateToTab(page, "Profile and contact");

    const addressCard = page
      .locator(".ant-card")
      .filter({ hasText: /Addresses/ });
    await expect(addressCard).toBeVisible({ timeout: 10000 });
    await addressCard.getByRole("button", { name: /add/i }).click();

    const modal = page.locator(".ant-modal");
    await expect(modal).toBeVisible({ timeout: 5000 });

    await modal.getByLabel(/address line 1/i).fill("742 Evergreen Terrace");
    await modal.getByLabel(/city/i).fill("Springfield");
    await modal.getByLabel(/country/i).fill("USA");

    const createResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/addresses") && resp.request().method() === "POST",
    );
    await modal.getByRole("button", { name: /ok/i }).click();
    await createResp;

    await expect(addressCard.getByText("742 Evergreen Terrace")).toBeVisible({
      timeout: 10000,
    });

    const addressItem = addressCard
      .locator(".ant-list-item")
      .filter({ hasText: "742 Evergreen Terrace" });
    await addressItem.locator('[aria-label="delete"]').click();
    const deleteResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/addresses") &&
        resp.request().method() === "DELETE",
    );
    await page
      .locator(".ant-popconfirm")
      .getByRole("button", { name: /ok|yes/i })
      .click();
    await deleteResp;

    await expect(
      addressCard.getByText("742 Evergreen Terrace"),
    ).not.toBeVisible({ timeout: 10000 });
  });
});

test.describe("Contact Modules - Pets", () => {
  test("should create a pet", async ({ page }) => {
    await setupVault(page, "pet");
    await goToContacts(page);
    await createContact(page, "PetTest", "User");

    await navigateToTab(page, "Social");

    const petsCard = page.locator(".ant-card").filter({ hasText: /Pets/ });
    await expect(petsCard).toBeVisible({ timeout: 10000 });
    await petsCard.getByRole("button", { name: /add/i }).click();
    const petModal = page.locator(".ant-modal").filter({ hasText: /add pet/i });
    await expect(petModal).toBeVisible({ timeout: 5000 });

    await petModal.getByPlaceholder(/name/i).fill("Buddy");
    // The portaled option can move outside the viewport while the modal
    // settles. Use the searchable control and verify the committed selection.
    const category = petModal.getByRole("combobox");
    await category.fill("Dog");
    await expect(
      page
        .locator(".ant-select-dropdown:visible")
        .getByTitle("Dog", { exact: true }),
    ).toBeVisible();
    await category.press("Enter");
    await expect(category).toHaveAttribute("aria-expanded", "false");
    await expect(petModal.getByTitle("Dog", { exact: true })).toHaveText("Dog");

    const responsePromise = page.waitForResponse(
      (resp) =>
        resp.url().includes("/pets") && resp.request().method() === "POST",
    );
    await petModal.getByRole("button", { name: /save/i }).click();
    const resp = await responsePromise;
    expect(resp.status()).toBe(201);
    expect(await resp.json()).toMatchObject({
      success: true,
      data: { name: "Buddy", pet_category_name: "Dog" },
    });

    await expect(petsCard.getByText("Buddy")).toBeVisible({ timeout: 10000 });
    await expect(petsCard.getByText("Dog")).toBeVisible({ timeout: 10000 });
  });
});

test.describe("Contact Modules - Calls", () => {
  test("should log a call", async ({ page }) => {
    await setupVault(page, "call-create");
    await goToContacts(page);
    await createContact(page, "CallTest", "User");

    await navigateToTab(page, "Notes and records", true);

    const callsCard = page.locator(".ant-card").filter({ hasText: /^Calls/ });
    await expect(callsCard).toBeVisible({ timeout: 10000 });
    await callsCard.getByRole("button", { name: /log call/i }).click();

    const modal = page.locator(".ant-modal").filter({ hasText: /log a call/i });
    await expect(modal).toBeVisible({ timeout: 5000 });

    const dateInput = modal.locator(".ant-picker-input input");
    await dateInput.fill("2026-04-10 09:30:00");
    await dateInput.press("Enter");

    await modal.locator(".ant-select").first().click();
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .filter({ hasText: /outgoing/i })
      .click();

    await modal.locator(".ant-input-number-input").fill("15");

    const reasonField = modal
      .locator(".ant-form-item")
      .filter({ hasText: /call reasons/i });
    await reasonField.locator(".ant-select").click();
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .filter({ hasText: /just to say hello/i })
      .click();

    const responsePromise = page.waitForResponse(
      (resp) =>
        resp.url().includes("/calls") && resp.request().method() === "POST",
    );
    await page.locator(".ant-modal-footer .ant-btn-primary").click();
    const resp = await responsePromise;
    expect(resp.status()).toBeLessThan(400);

    await expect(callsCard.getByText("outgoing")).toBeVisible({
      timeout: 10000,
    });
    await expect(callsCard.getByText("Just to say hello")).toBeVisible({
      timeout: 10000,
    });
  });
});

test.describe("Contact Modules - Loans", () => {
  test("should create a loan and toggle settled", async ({ page }) => {
    await setupVault(page, "loan-create");
    await goToContacts(page);
    await createContact(page, "LoanTest", "User");

    await navigateToTab(page, "Notes and records", true);

    const loansCard = page.locator(".ant-card").filter({ hasText: /^Loans/ });
    await expect(loansCard).toBeVisible({ timeout: 10000 });
    await loansCard.getByRole("button", { name: /add/i }).click();

    const modal = page.locator(".ant-modal").filter({ hasText: /add loan/i });
    await expect(modal).toBeVisible({ timeout: 5000 });

    await modal
      .locator(".ant-form-item")
      .filter({ hasText: /name/i })
      .first()
      .locator("input")
      .fill("Dinner money");

    await modal.locator(".ant-input-number-input").fill("50");

    const createResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/loans") && resp.request().method() === "POST",
    );
    await page.locator(".ant-modal-footer .ant-btn-primary").click();
    const resp = await createResp;
    expect(resp.status()).toBeLessThan(400);

    await expect(loansCard.getByText("Dinner money")).toBeVisible({
      timeout: 10000,
    });

    const toggleResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/toggle") && resp.request().method() === "PUT",
    );
    await loansCard.getByRole("button", { name: /settle/i }).click();
    const toggleResult = await toggleResp;
    expect(toggleResult.status()).toBeLessThan(400);

    await expect(loansCard.getByText("Settled", { exact: true })).toBeVisible({
      timeout: 10000,
    });
  });

  test("should create an item loan with quantity and due date", async ({
    page,
  }) => {
    await setupVault(page, "loan-item-create");
    await goToContacts(page);
    await createContact(page, "ItemLoanTest", "User");

    await navigateToTab(page, "Notes and records", true);

    const loansCard = page.locator(".ant-card").filter({ hasText: /^Loans/ });
    await expect(loansCard).toBeVisible({ timeout: 10000 });
    await loansCard.getByRole("button", { name: /add/i }).click();

    const modal = page.locator(".ant-modal").filter({ hasText: /add loan/i });
    await expect(modal).toBeVisible({ timeout: 5000 });

    await modal
      .locator(".ant-form-item")
      .filter({ hasText: /category/i })
      .locator(".ant-select")
      .click();
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .filter({ hasText: "Item" })
      .click();

    await modal
      .locator(".ant-form-item")
      .filter({ hasText: /name/i })
      .first()
      .locator("input")
      .fill("Camera kit");
    await modal
      .locator(".ant-form-item")
      .filter({ hasText: /item name/i })
      .locator("input")
      .fill("Sony Camera");
    await modal
      .locator(".ant-form-item")
      .filter({ hasText: /quantity/i })
      .locator(".ant-input-number-input")
      .fill("2");
    await modal.locator(".ant-picker").click();
    await page
      .locator(
        ".ant-picker-dropdown:visible .ant-picker-cell:not(.ant-picker-cell-disabled):not(.ant-picker-cell-today)",
      )
      .first()
      .click();

    const createResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/loans") && resp.request().method() === "POST",
    );
    await page.locator(".ant-modal-footer .ant-btn-primary").click();
    const resp = await createResp;
    expect(resp.status()).toBeLessThan(400);

    await expect(loansCard.getByText("Camera kit")).toBeVisible({
      timeout: 10000,
    });
    await expect(loansCard.getByText("Item", { exact: true })).toBeVisible({
      timeout: 10000,
    });
    await expect(loansCard.getByText("Sony Camera")).toBeVisible({
      timeout: 10000,
    });
    await expect(loansCard.getByText("Qty: 2")).toBeVisible({ timeout: 10000 });
    await expect(
      loansCard.getByText(/Due [A-Z][a-z]{2} \d{1,2}, \d{4}/),
    ).toBeVisible({ timeout: 10000 });

    const toggleResp = page.waitForResponse(
      (response) =>
        response.url().includes("/toggle") &&
        response.request().method() === "PUT",
    );
    await loansCard.getByRole("button", { name: /mark returned/i }).click();
    const toggleResult = await toggleResp;
    expect(toggleResult.status()).toBeLessThan(400);

    await expect(loansCard.getByText("Returned", { exact: true })).toBeVisible({
      timeout: 10000,
    });
  });
});

test.describe("Contact Modules - Goals", () => {
  test("should create a goal", async ({ page }) => {
    await setupVault(page, "goal-create");
    await goToContacts(page);
    await createContact(page, "GoalTest", "User");

    await navigateToTab(page, "Goals");

    const goalsCard = page.locator(".ant-card").filter({ hasText: /^Goals/ });
    await expect(goalsCard).toBeVisible({ timeout: 10000 });
    await goalsCard.getByRole("button", { name: /add/i }).click();

    const input = goalsCard.getByPlaceholder(/goal name/i);
    await expect(input).toBeVisible({ timeout: 5000 });
    await input.fill("Learn Spanish");

    const responsePromise = page.waitForResponse(
      (resp) =>
        resp.url().includes("/goals") && resp.request().method() === "POST",
    );
    await goalsCard.getByRole("button", { name: /^add$/i }).click();
    const resp = await responsePromise;
    expect(resp.status()).toBeLessThan(400);

    await expect(goalsCard.getByText("Learn Spanish")).toBeVisible({
      timeout: 10000,
    });
  });
});

test.describe("Contact Modules - Contact Information", () => {
  test("should create a contact info entry", async ({ page }) => {
    await setupVault(page, "cinfo-create");
    await goToContacts(page);
    await createContact(page, "CInfoTest", "User");

    await navigateToTab(page, "Profile and contact");

    const infoCard = page
      .locator(".ant-card")
      .filter({ hasText: "Contact Information" });
    await expect(infoCard).toBeVisible({ timeout: 10000 });
    await infoCard.getByRole("button", { name: /add/i }).click();
    const infoModal = page
      .locator(".ant-modal")
      .filter({ hasText: /add contact information/i });
    await expect(infoModal).toBeVisible({ timeout: 5000 });

    await infoModal.locator(".ant-select:visible").click();
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .first()
      .click();

    const valueInput = infoModal.getByPlaceholder(/value/i);
    await expect(valueInput).toBeVisible({ timeout: 5000 });
    await valueInput.fill("test@example.com");

    const responsePromise = page.waitForResponse(
      (resp) =>
        resp.url().includes("/contactInformation") &&
        resp.request().method() === "POST",
    );
    await infoModal.getByRole("button", { name: /save/i }).click();
    const resp = await responsePromise;
    expect(resp.status()).toBeLessThan(400);

    await expect(infoCard.getByText("test@example.com")).toBeVisible({
      timeout: 10000,
    });
  });
});

test.describe("Contact Modules - Contact Information Delete", () => {
  test("should add and delete a contact info entry", async ({ page }) => {
    await setupVault(page, "cinfo-del");
    await goToContacts(page);
    await createContact(page, "CInfoDelTest", "User");

    await navigateToTab(page, "Profile and contact");

    const infoCard = page
      .locator(".ant-card")
      .filter({ hasText: "Contact Information" });
    await expect(infoCard).toBeVisible({ timeout: 10000 });
    await infoCard.getByRole("button", { name: /add/i }).click();
    const infoModal = page
      .locator(".ant-modal")
      .filter({ hasText: /add contact information/i });
    await expect(infoModal).toBeVisible({ timeout: 5000 });

    await infoModal.locator(".ant-select:visible").click();
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .first()
      .click();

    const valueInput = infoModal.getByPlaceholder(/value/i);
    await expect(valueInput).toBeVisible({ timeout: 5000 });
    await valueInput.fill("+1-555-0199");

    const createResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/contactInformation") &&
        resp.request().method() === "POST",
    );
    await infoModal.getByRole("button", { name: /save/i }).click();
    await createResp;

    await expect(infoCard.getByText("+1-555-0199")).toBeVisible({
      timeout: 10000,
    });

    const infoItem = infoCard
      .locator(".ant-list-item")
      .filter({ hasText: "+1-555-0199" });
    await infoItem.locator('[aria-label="delete"]').click();
    const deleteResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/contactInformation") &&
        resp.request().method() === "DELETE",
    );
    await page
      .locator(".ant-popconfirm")
      .getByRole("button", { name: /ok|yes/i })
      .click();
    await deleteResp;

    await expect(infoCard.getByText("+1-555-0199")).not.toBeVisible({
      timeout: 10000,
    });
  });
});

test.describe("Contact Modules - Tasks Toggle", () => {
  test("should show toggle button for completed tasks", async ({ page }) => {
    await setupVault(page, "task-toggle");
    await goToContacts(page);
    await createContact(page, "TaskToggle", "User");

    await navigateToTab(page, "Notes and records", true);

    const tasksCard = page.locator(".ant-card").filter({ hasText: /^Tasks/ });
    await expect(tasksCard).toBeVisible({ timeout: 10000 });
    await expect(tasksCard.getByText(/show completed/i)).toBeVisible({
      timeout: 10000,
    });
  });

  test("should create task, toggle it, and see it in completed section", async ({
    page,
  }) => {
    await setupVault(page, "task-complete");
    await goToContacts(page);
    await createContact(page, "TaskComplete", "User");

    await navigateToTab(page, "Notes and records", true);

    const tasksCard = page.locator(".ant-card").filter({ hasText: /^Tasks/ });
    await expect(tasksCard).toBeVisible({ timeout: 10000 });

    await tasksCard.getByRole("button", { name: /add/i }).click();
    const input = tasksCard.getByPlaceholder(/task/i);
    await expect(input).toBeVisible({ timeout: 5000 });
    await input.fill("Complete me");

    const createResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/tasks") && resp.request().method() === "POST",
    );
    await tasksCard
      .getByRole("button", { name: /save|add|ok/i })
      .first()
      .click();
    await createResp;
    await expect(tasksCard.getByText("Complete me")).toBeVisible({
      timeout: 10000,
    });

    const toggleResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/toggle") && resp.request().method() === "PUT",
    );
    await tasksCard.locator(".ant-checkbox").first().click();
    await toggleResp;

    await tasksCard.getByText(/show completed/i).click();
    await expect(tasksCard.getByText(/hide completed/i)).toBeVisible({
      timeout: 10000,
    });
    await expect(tasksCard.getByText("Complete me").first()).toBeVisible({
      timeout: 10000,
    });
  });
});

test.describe("Contact Modules - Labels", () => {
  test("should add and remove a label from a contact", async ({ page }) => {
    await setupVault(page, "labels");
    const vaultUrl = page.url();

    // First create a label in vault settings
    await page.goto(vaultUrl + "/settings");
    await expect(page.locator(".ant-tabs")).toBeVisible({ timeout: 10000 });
    await page.getByRole("tab", { name: "Labels" }).click();
    await page.waitForLoadState("networkidle");

    const nameInput = page.getByPlaceholder("Name");
    await expect(nameInput).toBeVisible({ timeout: 10000 });
    await nameInput.fill("e2e-test-label");

    const labelResponse = page.waitForResponse(
      (resp) =>
        resp.url().includes("/labels") && resp.request().method() === "POST",
    );
    await page.getByRole("button", { name: "Add" }).click();
    await labelResponse;
    await page.waitForLoadState("networkidle");
    await expect(page.getByText("e2e-test-label")).toBeVisible({
      timeout: 10000,
    });

    // Now create a contact and add the label
    await page.goto(vaultUrl);
    await page.waitForLoadState("networkidle");
    await goToContacts(page);
    await createContact(page, "LabelTest", "User");

    await navigateToTab(page, "Profile and contact");

    const labelsCard = page.locator(".ant-card").filter({ hasText: "Labels" });
    await expect(labelsCard).toBeVisible({ timeout: 10000 });
    await labelsCard.getByRole("button", { name: /add/i }).click();

    const modal = page.locator(".ant-modal").filter({ hasText: /add label/i });
    await expect(modal).toBeVisible({ timeout: 5000 });

    // Select the label from dropdown
    await modal.locator(".ant-select").click();
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .filter({ hasText: "e2e-test-label" })
      .click();

    const addResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/labels") && resp.request().method() === "POST",
    );
    await modal.getByRole("button", { name: /save/i }).click();
    await addResp;

    // Verify label appears as a tag
    await expect(
      labelsCard.locator(".ant-tag").filter({ hasText: "e2e-test-label" }),
    ).toBeVisible({ timeout: 10000 });

    // Delete the label from the contact
    const deleteResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/labels") && resp.request().method() === "DELETE",
    );
    await labelsCard
      .locator(".ant-tag")
      .filter({ hasText: "e2e-test-label" })
      .locator('[aria-label="delete"]')
      .click();
    await deleteResp;

    await expect(
      labelsCard.locator(".ant-tag").filter({ hasText: "e2e-test-label" }),
    ).not.toBeVisible({ timeout: 10000 });
  });

  test("should create a new label from the contact Labels dropdown", async ({ page }) => {
    await setupVault(page, "labelcreate");
    const vaultUrl = page.url();
    await goToContacts(page);
    await createContact(page, "LabelCreate", "User");

    await navigateToTab(page, "Profile and contact");

    const labelsCard = page.locator(".ant-card").filter({ hasText: "Labels" });
    await expect(labelsCard).toBeVisible({ timeout: 10000 });
    await labelsCard.getByRole("button", { name: /add/i }).click();

    const modal = page.locator(".ant-modal").filter({ hasText: /add label/i });
    await expect(modal).toBeVisible({ timeout: 5000 });

    // The vault has no labels yet; the vault owner (Manager) can type a new name.
    await modal.getByRole("combobox").fill("Climbing buddies");
    const createOption = page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .filter({ hasText: 'Create "Climbing buddies"' });
    await expect(createOption).toBeVisible({ timeout: 5000 });
    if (process.env.LABEL_CREATE_SCREENSHOT_PATH) {
      await page.screenshot({ path: process.env.LABEL_CREATE_SCREENSHOT_PATH });
    }
    await createOption.click();

    const assignResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/labels/by-name") &&
        resp.request().method() === "POST",
    );
    await modal.getByRole("button", { name: /save/i }).click();
    expect((await assignResp).status()).toBe(201);

    await expect(
      labelsCard.locator(".ant-tag").filter({ hasText: "Climbing buddies" }),
    ).toBeVisible({ timeout: 10000 });

    // The new label is a regular vault label, editable in Vault Settings.
    await page.goto(vaultUrl + "/settings");
    await page.getByRole("tab", { name: "Labels" }).click();
    await expect(page.getByText("Climbing buddies")).toBeVisible({
      timeout: 10000,
    });
  });
});

test.describe("Contact Modules - Important Dates", () => {
  test("should add and delete an important date", async ({ page }) => {
    await setupVault(page, "idate");
    await goToContacts(page);
    await createContact(page, "DateTest", "User");

    await navigateToTab(page, "Profile and contact");

    const datesCard = page
      .locator(".ant-card")
      .filter({ hasText: "Important Dates" });
    await expect(datesCard).toBeVisible({ timeout: 10000 });

    await datesCard.getByRole("button", { name: /add/i }).click();

    const modal = page
      .locator(".ant-modal")
      .filter({ hasText: /important date/i });
    await expect(modal).toBeVisible({ timeout: 5000 });

    await modal.getByLabel(/label/i).fill("Graduation Day");

    const dateFormItem = modal
      .locator(".ant-form-item")
      .filter({ hasText: "Date" })
      .last();
    const dateSelects = dateFormItem.locator(".ant-select");
    await dateSelects.nth(1).click();
    await page
      .locator(".ant-select-dropdown")
      .last()
      .locator(".ant-select-item-option")
      .nth(5)
      .click();
    await dateSelects.nth(2).click();
    await page
      .locator(".ant-select-dropdown")
      .last()
      .locator(".ant-select-item-option")
      .first()
      .click();
    await modal.locator(".ant-modal-header").click();

    const createResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/dates") && resp.request().method() === "POST",
    );
    await modal.getByRole("button", { name: /ok/i }).click();
    await createResp;

    await expect(datesCard.getByText("Graduation Day")).toBeVisible({
      timeout: 10000,
    });

    // Delete the important date (skip seed dates Birthdate/Deceased date, target our created one)
    const dateItem = datesCard
      .locator(".ant-list-item")
      .filter({ hasText: "Graduation Day" });
    await dateItem.locator('[aria-label="delete"]').click();
    const deleteResp = page.waitForResponse(
      (resp) =>
        resp.url().includes("/dates") && resp.request().method() === "DELETE",
    );
    await page
      .locator(".ant-popconfirm")
      .getByRole("button", { name: /ok|yes/i })
      .click();
    await deleteResp;

    await expect(datesCard.getByText("Graduation Day")).not.toBeVisible({
      timeout: 10000,
    });
  });
});

test.describe("Contact Modules - Important Date Auto-fill", () => {
  test("important date with seed type auto-fills label", async ({ page }) => {
    await setupVault(page, "idate-autofill");
    await goToContacts(page);
    await createContact(page, "Date", "Test");

    await navigateToTab(page, "Profile and contact");

    const datesCard = page
      .locator(".ant-card")
      .filter({ hasText: "Important Dates" });
    await expect(datesCard).toBeVisible({ timeout: 10000 });

    await datesCard.getByRole("button", { name: /add/i }).click();

    const modal = page.locator(".ant-modal:visible");
    await expect(modal).toBeVisible({ timeout: 5000 });

    // Select "Birthdate" from the date type dropdown (must select type FIRST, it auto-fills label)
    const dateTypeSelect = modal
      .locator(".ant-form-item")
      .filter({ hasText: "Date Type" })
      .locator(".ant-select");
    await dateTypeSelect.click();
    await page
      .locator(".ant-select-dropdown:visible .ant-select-item-option")
      .filter({ hasText: "Birthdate" })
      .click();

    // Label auto-filled with "Birthdate"
    const labelInput = modal
      .locator(".ant-form-item")
      .filter({ hasText: "Label" })
      .locator("input");
    await expect(labelInput).toHaveValue("Birthdate", { timeout: 5000 });

    const dateFormItem2 = modal
      .locator(".ant-form-item")
      .filter({ hasText: "Date" })
      .last();
    const dateSelects2 = dateFormItem2.locator(".ant-select");
    await dateSelects2.nth(1).click();
    await page
      .locator(".ant-select-dropdown")
      .last()
      .locator(".ant-select-item-option")
      .nth(5)
      .click();
    await dateSelects2.nth(2).click();
    await page
      .locator(".ant-select-dropdown")
      .last()
      .locator(".ant-select-item-option")
      .first()
      .click();
    await modal.locator(".ant-modal-header").click();

    const responsePromise = page.waitForResponse(
      (resp) =>
        resp.url().includes("/dates") && resp.request().method() === "POST",
    );
    await modal.getByRole("button", { name: /ok/i }).click();
    const resp = await responsePromise;
    expect(resp.status()).toBeLessThan(400);

    await expect(datesCard.getByText("Birthdate").first()).toBeVisible({
      timeout: 10000,
    });
  });
});
