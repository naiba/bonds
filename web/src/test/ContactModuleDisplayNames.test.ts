import { describe, expect, it } from "vitest";
import { CONTACT_MODULE_TITLE_KEYS } from "@/pages/contact/modules/contactModuleTitleKeys";
import de from "@/locales/de.json";
import en from "@/locales/en.json";
import es from "@/locales/es.json";
import fr from "@/locales/fr.json";
import ptBR from "@/locales/pt-BR.json";
import ptPT from "@/locales/pt-PT.json";
import zh from "@/locales/zh.json";

// Issue #317: the layout editor and the contact page used different catalogs
// for the same module. These checks keep one frontend name per module key.
// The Go test TestContactModuleTitleKeysMatchRegistry keeps the map keys in
// sync with the server registry.
const moduleComponentSources = import.meta.glob<string>(
  "../pages/contact/modules/*Module.tsx",
  { query: "?raw", import: "default", eager: true },
);

const MODULE_COMPONENT_FILES: Record<string, string> = {
  activities: "ActivitiesModule",
  addresses: "AddressesModule",
  calls: "CallsModule",
  contact_information: "ContactInfoModule",
  documents: "DocumentsModule",
  feed: "FeedModule",
  gifts: "GiftsModule",
  goals: "GoalsModule",
  groups: "GroupsModule",
  important_dates: "ImportantDatesModule",
  jobs: "JobsModule",
  labels: "LabelsModule",
  loans: "LoansModule",
  notes: "NotesModule",
  pets: "PetsModule",
  photos: "PhotosModule",
  quick_facts: "QuickFactsModule",
  relationship_network: "RelationshipNetworkModule",
  relationships: "RelationshipsModule",
  religion: "ReligionModule",
  reminders: "RemindersModule",
  tasks: "TasksModule",
};

const LOCALE_CATALOGS: Record<string, unknown> = {
  de,
  en,
  es,
  fr,
  "pt-BR": ptBR,
  "pt-PT": ptPT,
  zh,
};

function lookupTranslation(catalog: unknown, dottedKey: string): unknown {
  return dottedKey
    .split(".")
    .reduce<unknown>(
      (node, segment) =>
        node && typeof node === "object"
          ? (node as Record<string, unknown>)[segment]
          : undefined,
      catalog,
    );
}

describe("contact module display names", () => {
  it("has a non-empty name for every module in every locale", () => {
    for (const [locale, catalog] of Object.entries(LOCALE_CATALOGS)) {
      for (const [moduleKey, titleKey] of Object.entries(
        CONTACT_MODULE_TITLE_KEYS,
      )) {
        const value = lookupTranslation(catalog, titleKey);
        expect(typeof value, `${locale} ${moduleKey} ${titleKey}`).toBe(
          "string",
        );
        expect((value as string).trim(), `${locale} ${moduleKey}`).not.toBe(
          "",
        );
      }
    }
  });

  it("renders every module heading through the shared name map", () => {
    for (const [moduleKey, fileName] of Object.entries(
      MODULE_COMPONENT_FILES,
    )) {
      const source =
        moduleComponentSources[`../pages/contact/modules/${fileName}.tsx`];
      expect(source, fileName).toBeDefined();
      expect(source, fileName).toContain(
        `CONTACT_MODULE_TITLE_KEYS.${moduleKey}`,
      );
      const titleKey =
        CONTACT_MODULE_TITLE_KEYS[
          moduleKey as keyof typeof CONTACT_MODULE_TITLE_KEYS
        ];
      expect(source, fileName).not.toContain(`t("${titleKey}")`);
    }
  });
});
