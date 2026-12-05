import { afterEach, describe, expect, it } from "vitest";
import i18n from "@/i18n";
import { sectionNavCards } from "@/pages/contact/sectionNavCards";
import type { ContactTabPage } from "@/api";
import { CONTACT_MODULE_TITLE_KEYS } from "@/pages/contact/modules/contactModuleTitleKeys";

const page = (name: string, cards: string[]): ContactTabPage => ({
  id: 1,
  name,
  slug: name.toLowerCase(),
  type: "contact",
  modules: cards.map((n, i) => ({ id: i + 1, name: n, type: n.toLowerCase(), position: i })),
});

describe("sectionNavCards", () => {
  it("lists the cards of a multi-card section", () => {
    const cards = sectionNavCards(page("Profile and contact", ["Important dates", "Labels", "Addresses"]), i18n.t);
    expect(cards.map((c) => c.name)).toEqual(["Important dates", "Labels", "Addresses"]);
  });

  it("keeps a single card whose name differs from the section", () => {
    // "Summary" holding "Contact summary" is worth showing.
    expect(sectionNavCards(page("Summary", ["Contact summary"]), i18n.t).map((c) => c.name)).toEqual([
      "Contact summary",
    ]);
  });

  it("drops a lone card that merely restates the section name", () => {
    // "Activities > Activities" tells the reader nothing, and two buttons with
    // the same accessible name in one nav are ambiguous to a screen reader.
    expect(sectionNavCards(page("Activities", ["Activities"]), i18n.t)).toEqual([]);
    expect(sectionNavCards(page("Goals", ["Goals"]), i18n.t)).toEqual([]);
    expect(sectionNavCards(page("Relationship network", ["Relationship network"]), i18n.t)).toEqual([]);
  });

  it("ignores case and spacing when comparing", () => {
    expect(sectionNavCards(page("Relationship network", ["Relationship  Network"]), i18n.t)).toEqual([]);
  });

  it("keeps a name-sharing card when it has siblings", () => {
    // With siblings present, the section and the card are demonstrably
    // different things, and the card is a distinct scroll target: renaming a
    // page to match one of its cards must not silently delete that card.
    const cards = sectionNavCards(page("Social", ["Social", "Pets", "Groups"]), i18n.t);
    expect(cards.map((c) => c.name)).toEqual(["Social", "Pets", "Groups"]);
  });

  it("only ever folds the lone-card case", () => {
    // The fold exists to stop "Activities > Activities" — a nav entry that
    // duplicates its own section header and nothing else. Any layout with
    // more than one card keeps every card.
    for (const p of [
      page("Notes and records", ["Notes", "Documents", "Notes and records"]),
      page("Social", ["Social", "Pets"]),
    ]) {
      expect(sectionNavCards(p, i18n.t)).toHaveLength(p.modules?.length ?? 0);
    }
  });

  it("handles a section with no cards", () => {
    expect(sectionNavCards({ id: 1, name: "Empty", slug: "empty", modules: [] }, i18n.t)).toEqual([]);
    expect(sectionNavCards({ id: 1, name: "Empty", slug: "empty" }, i18n.t)).toEqual([]);
  });

  // Issue #317: the tabs API returns server catalog names that drifted from
  // the card headings. The navigation must show the same name as the card.
  describe("under German", () => {
    afterEach(async () => {
      await i18n.changeLanguage("en");
    });

    const germanPage = (name: string, cards: Array<[string, string]>): ContactTabPage => ({
      id: 2,
      name,
      slug: "contact",
      type: "contact",
      modules: cards.map(([type, serverName], index) => ({
        id: index + 1,
        type,
        name: serverName,
        position: index,
      })),
    });

    it("labels cards with the card heading instead of the server name", async () => {
      await i18n.changeLanguage("de");
      const cards = sectionNavCards(
        germanPage("Profil und Kontakt", [
          ["important_dates", "Wichtige Termine"],
          ["labels", "Labels"],
          ["future_module", "Server fallback name"],
        ]),
        i18n.t,
      );
      expect(cards.map((card) => card.name)).toEqual([
        i18n.t(CONTACT_MODULE_TITLE_KEYS.important_dates),
        i18n.t(CONTACT_MODULE_TITLE_KEYS.labels),
        "Server fallback name",
      ]);
      expect(cards[0].name).toBe("Wichtige Daten");
      expect(cards[1].name).toBe("Bezeichnungen");
      expect(cards.map((card) => card.id)).toEqual([1, 2, 3]);
    });

    it("folds a lone card by its resolved name", async () => {
      await i18n.changeLanguage("de");
      // Server name differs, but the card heading equals the section name.
      expect(
        sectionNavCards(germanPage("Aktivitäten", [["activities", "Aktivitäten (Server)"]]), i18n.t),
      ).toEqual([]);
      expect(
        sectionNavCards(germanPage("Ziele", [["goals", "Ziele"]]), i18n.t),
      ).toEqual([]);
      expect(
        sectionNavCards(germanPage("Labels", [["labels", "Labels"]]), i18n.t).map((card) => card.name),
      ).toEqual(["Bezeichnungen"]);
    });
  });
});
