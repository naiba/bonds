// Single source of truth for the display name of each contact page module.
// The contact page headings and the contact layout editor both resolve module
// names through this map. Do not render the server-provided module `name` in
// the editor or hard-code a different heading key in a module component: the
// two catalogs drifted apart before (issue #317, e.g. de "Wichtige Termine" vs
// "Wichtige Daten"). Keys must match server models.ContactModuleDefinitions.
export const CONTACT_MODULE_TITLE_KEYS = {
  activities: "modules.activities.title",
  addresses: "modules.addresses.title",
  calls: "modules.calls.title",
  contact_information: "modules.contact_info.title",
  contact_summary: "contact.layout.contact_summary_module",
  documents: "modules.documents.title",
  feed: "contact.detail.feed.title",
  gifts: "modules.gifts.title",
  goals: "modules.goals.title",
  groups: "contact.detail.groups.title",
  important_dates: "modules.important_dates.title",
  jobs: "contact.detail.job_info",
  labels: "contact.detail.labels.title",
  loans: "modules.loans.title",
  notes: "modules.notes.title",
  pets: "modules.pets.title",
  photos: "modules.photos.title",
  quick_facts: "modules.quick_facts.title",
  relationship_network: "contact.detail.summary.network",
  relationships: "modules.relationships.title",
  religion: "contact.detail.religion",
  reminders: "modules.reminders.title",
  tasks: "modules.tasks.title",
} as const satisfies Record<string, string>;

export type ContactModuleKey = keyof typeof CONTACT_MODULE_TITLE_KEYS;

export function contactModuleTitleKey(moduleKey: string): string | undefined {
  return Object.hasOwn(CONTACT_MODULE_TITLE_KEYS, moduleKey)
    ? CONTACT_MODULE_TITLE_KEYS[moduleKey as ContactModuleKey]
    : undefined;
}
