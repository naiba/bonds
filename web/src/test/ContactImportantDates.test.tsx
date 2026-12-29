import { describe, expect, it } from "vitest";
import type { ImportantDate } from "@/api";
import {
  areImportantDateDraftsValid,
  buildImportantDateChanges,
  buildImportantDateCreates,
  committedImportantDateDrafts,
  restoreImportantDateIDs,
  submittedImportantDateDrafts,
  createEmptyImportantDateDraft,
  importantDatesToDrafts,
} from "@/pages/contact/contactImportantDates";

const birthdate: ImportantDate = {
  id: 10,
  contact_id: "contact-1",
  label: "Birthdate",
  date_precision: "full",
  year: 1990,
  month: 6,
  day: 15,
  calendar_type: "gregorian",
  contact_important_date_type_id: 1,
  remind_me: true,
};

const anniversary: ImportantDate = {
  id: 11,
  contact_id: "contact-1",
  label: "Wedding anniversary",
  date_precision: "month_day",
  month: 9,
  day: 6,
  calendar_type: "gregorian",
  contact_important_date_type_id: 3,
  remind_me: false,
};

describe("contact important-date aggregate helpers", () => {
  it("retains untouched legacy spacing and uses the trimmed rename on replay", () => {
    const [legacy] = importantDatesToDrafts([
      { ...anniversary, label: " Bloom " },
    ]);
    const saved = committedImportantDateDrafts(
      submittedImportantDateDrafts([legacy], [legacy]),
      [],
    );
    expect(saved[0].label).toBe(" Bloom ");
    expect(buildImportantDateChanges(saved, [legacy]).update).toEqual([]);
    const renamed = { ...legacy, label: " Spring " };
    const { update } = buildImportantDateChanges(saved, [renamed]);
    expect(update).toMatchObject([
      { important_date: { changed_fields: ["label"], label: "Spring" } },
    ]);
    const after = committedImportantDateDrafts(
      submittedImportantDateDrafts(saved, [renamed]),
      [],
    );
    expect(after[0].label).toBe("Spring");
    expect(buildImportantDateChanges(after, [renamed]).update).toEqual([]);
  });

  it("keeps the confirmed label when a padded edit only changes the switch", () => {
    const [date] = importantDatesToDrafts([
      { ...anniversary, label: "Bloom", remind_me: false },
    ]);
    const changed = { ...date, label: " Bloom ", remind_me: true };
    const { update } = buildImportantDateChanges([date], [changed]);
    expect(update?.[0].important_date?.changed_fields).toEqual(["remind_me"]);
    const saved = committedImportantDateDrafts(
      submittedImportantDateDrafts([date], [changed]),
      [],
    );
    expect(
      buildImportantDateChanges(saved, [{ ...date, remind_me: true }]).update,
    ).toEqual([]);
  });

  it("compares the submitted profile label after a lost receipt", () => {
    const [draft] = importantDatesToDrafts([anniversary]);
    const padded = { ...draft, id: undefined, label: "  Bloom  " };
    expect(buildImportantDateCreates([padded])[0].label).toBe("Bloom");
    const saved = committedImportantDateDrafts(
      submittedImportantDateDrafts([], [padded]),
      [19],
    );
    const retry = { ...draft, id: 19, label: "Bloom", remind_me: true };
    const { update } = buildImportantDateChanges(saved, [retry]);
    expect(update).toMatchObject([
      { id: 19, important_date: { changed_fields: ["remind_me"] } },
    ]);
    expect(
      buildImportantDateChanges(saved, [{ ...padded, id: 19 }]).update,
    ).toEqual([]);
    expect(
      buildImportantDateChanges(saved, [{ ...retry, label: " Bloom " }]),
    ).toEqual(buildImportantDateChanges(saved, [retry]));
    const renamed = { ...retry, label: " Spring " };
    expect(buildImportantDateChanges(saved, [renamed]).update).toMatchObject([
      {
        important_date: {
          label: "Spring",
          changed_fields: ["label", "remind_me"],
        },
      },
    ]);
  });

  it("binds identical new rows in request order and retires removed rows only once", () => {
    const [existing] = importantDatesToDrafts([birthdate]);
    const added = () => ({
      ...createEmptyImportantDateDraft(),
      label: "Garden Day",
      calendarDate: {
        calendarType: "gregorian" as const,
        day: 9,
        month: 4,
        year: 2025,
      },
      remind_me: true,
    });
    const first = added();
    const second = added();
    const saved = committedImportantDateDrafts(
      [first, existing, second],
      [83, 90],
    );
    expect(saved).toEqual([
      { ...first, id: 83 },
      existing,
      { ...second, id: 90 },
    ]);
    expect(buildImportantDateChanges(saved, saved)).toEqual({
      create: [],
      update: [],
      delete: [],
    });
    expect(restoreImportantDateIDs(saved, [second, existing, first])).toEqual([
      saved[2],
      existing,
      saved[0],
    ]);
    const next = restoreImportantDateIDs(saved, [
      { ...second, label: "Seed Day" },
      existing,
    ]);
    expect(next).toEqual([{ ...saved[2], label: "Seed Day" }, existing]);
    expect(buildImportantDateChanges(saved, next)).toEqual({
      create: [],
      update: [
        {
          id: 90,
          important_date: expect.objectContaining({
            label: "Seed Day",
            day: 9,
          }),
        },
      ],
      delete: [83],
    });
    expect(
      buildImportantDateChanges(committedImportantDateDrafts(next, []), next),
    ).toEqual({
      create: [],
      update: [],
      delete: [],
    });
  });

  it.each([birthdate, anniversary])(
    "only sends an explicit change to the original reminder switch for $label",
    (date) => {
      const [draft] = importantDatesToDrafts([date]);
      const renamed = { ...draft, label: "Revised" };
      const change = (remind_me: boolean) => {
        const { update } = buildImportantDateChanges(
          [draft],
          [{ ...renamed, remind_me }],
        );
        expect(update).toHaveLength(1);
        const payload = update?.[0].important_date;
        if (!payload) throw new Error("Missing renamed important date");
        return payload;
      };
      expect(
        JSON.parse(JSON.stringify(change(!!date.remind_me))),
      ).not.toHaveProperty("remind_me");
      expect(change(!date.remind_me).remind_me).toBe(!date.remind_me);
    },
  );

  it.each([
    { month: 9, day: 25, lunarMonth: 8, lunarDay: 15, lunarYear: 2026 },
    { month: 2, day: 2, lunarMonth: 12, lunarDay: 15, lunarYear: 2025 },
    { month: 10, day: 9, lunarMonth: 8, lunarDay: 30, lunarYear: 2026 },
    { month: 7, day: 28, lunarMonth: -6, lunarDay: 15, lunarYear: 2026 },
  ])(
    "keeps the original lunar date projected to 2026-$month-$day when editing a profile",
    ({ month, day, lunarMonth, lunarDay, lunarYear }) => {
      const date = {
        ...birthdate,
        calendar_type: "lunar",
        year: 2026,
        month,
        day,
        original_month: lunarMonth,
        original_day: lunarDay,
      };
      const [draft] = importantDatesToDrafts([date]);
      expect(draft.calendarDate).toEqual({
        calendarType: "lunar",
        datePrecision: "full",
        year: lunarYear,
        month: lunarMonth,
        day: lunarDay,
      });
      expect(buildImportantDateChanges([draft], [draft]).update).toEqual([]);
      const renamed = { ...draft, label: "Family celebration" };
      expect(buildImportantDateChanges([draft], [renamed]).update).toEqual([
        {
          id: date.id,
          important_date: expect.objectContaining({
            label: renamed.label,
            calendar_type: "lunar",
            date_precision: "full",
            original_year: lunarYear,
            original_month: lunarMonth,
            original_day: lunarDay,
            year: 2026,
            month,
            day,
            remind_me: undefined,
          }),
        },
      ]);
      const edited = {
        ...draft,
        calendarDate: { ...draft.calendarDate!, year: lunarYear + 1 },
      };
      expect(buildImportantDateChanges([draft], [edited]).update).toEqual([
        {
          id: date.id,
          important_date: expect.objectContaining({
            original_year: lunarYear + 1,
          }),
        },
      ]);
    },
  );

  it("compares a yearless lunar anniversary by its original month and day", () => {
    const date = {
      ...anniversary,
      calendar_type: "lunar",
      month: 7,
      day: 16,
      original_month: -6,
      original_day: 15,
    };
    const legacy = { ...date, year: 2000, date_precision: "full" };
    const legacyDrafts = importantDatesToDrafts([legacy]);
    expect(legacyDrafts[0]?.calendarDate).toMatchObject({
      year: null,
      calendarType: "lunar",
      month: -6,
    });
    expect(
      buildImportantDateChanges(legacyDrafts, legacyDrafts).update,
    ).toEqual([]);
    const drafts = importantDatesToDrafts([date]);
    expect(buildImportantDateChanges(drafts, drafts).update).toEqual([]);

    const edited = {
      ...drafts[0]!,
      calendarDate: { ...drafts[0]!.calendarDate!, day: 16 },
    };
    expect(buildImportantDateChanges(drafts, [edited]).update).toEqual([
      {
        id: date.id,
        important_date: expect.objectContaining({
          original_month: -6,
          original_day: 16,
          date_precision: "month_day",
        }),
      },
    ]);
  });

  it.each(["full", undefined])(
    "edits the original lunar date without a Gregorian projection (precision %s)",
    (precision) => {
      const date: ImportantDate = {
        id: 12,
        label: "Mid-Autumn",
        calendar_type: "lunar",
        date_precision: precision,
        original_year: 2026,
        original_month: 8,
        original_day: 15,
        remind_me: true,
      };
      const drafts = importantDatesToDrafts([date]);
      const draft = drafts[0]!;
      expect(draft.calendarDate).toMatchObject({
        datePrecision: "full",
        year: 2026,
        month: 8,
        day: 15,
      });
      expect(buildImportantDateChanges(drafts, drafts).update).toEqual([]);
      const renamed = { ...draft, label: "Family celebration" };
      expect(buildImportantDateChanges(drafts, [renamed]).update).toEqual([
        {
          id: date.id,
          important_date: expect.objectContaining({
            label: renamed.label,
            original_year: 2026,
            original_month: 8,
            original_day: 15,
            remind_me: undefined,
          }),
        },
      ]);
      const moved = {
        ...draft,
        calendarDate: { ...draft.calendarDate!, year: 2027 },
      };
      expect(buildImportantDateChanges(drafts, [moved]).update).toEqual([
        {
          id: date.id,
          important_date: expect.objectContaining({ original_year: 2027 }),
        },
      ]);
    },
  );

  it("does not emit updates for unchanged dates", () => {
    const drafts = importantDatesToDrafts([birthdate, anniversary]);

    expect(buildImportantDateChanges(drafts, drafts)).toEqual({
      create: [],
      update: [],
      delete: [],
    });
  });

  it("builds create, update, and delete mutations from the edited collection", () => {
    const drafts = importantDatesToDrafts([birthdate, anniversary]);
    const changedBirthdate = {
      ...drafts[0]!,
      calendarDate: {
        ...drafts[0]!.calendarDate!,
        year: 1991,
      },
    };
    const newDate = {
      ...createEmptyImportantDateDraft(),
      label: "Graduation",
      calendarDate: {
        calendarType: "gregorian" as const,
        datePrecision: "year" as const,
        year: 2012,
        month: null,
        day: null,
      },
    };

    const changes = buildImportantDateChanges(drafts, [
      changedBirthdate,
      newDate,
    ]);

    expect(changes.create).toEqual([
      expect.objectContaining({
        label: "Graduation",
        date_precision: "year",
        year: 2012,
      }),
    ]);
    expect(changes.update).toEqual([
      {
        id: 10,
        important_date: expect.objectContaining({
          label: "Birthdate",
          year: 1991,
        }),
      },
    ]);
    expect(changes.delete).toEqual([11]);
  });

  it("requires every added row to have a label and a complete precision", () => {
    expect(areImportantDateDraftsValid([])).toBe(true);
    expect(areImportantDateDraftsValid([createEmptyImportantDateDraft()])).toBe(
      false,
    );
    expect(
      areImportantDateDraftsValid([
        {
          ...createEmptyImportantDateDraft(),
          label: "Known year",
          calendarDate: {
            calendarType: "gregorian",
            datePrecision: "year",
            year: 2000,
            month: null,
            day: null,
          },
        },
      ]),
    ).toBe(true);
  });

  it("serializes all valid dates during contact creation", () => {
    const creates = buildImportantDateCreates(
      importantDatesToDrafts([birthdate, anniversary]).map((draft) => ({
        ...draft,
        id: undefined,
      })),
    );

    expect(creates).toHaveLength(2);
    expect(creates[0]).toEqual(
      expect.objectContaining({
        contact_important_date_type_id: 1,
        date_precision: "full",
        year: 1990,
      }),
    );
    expect(creates[1]).toEqual(
      expect.objectContaining({
        contact_important_date_type_id: 3,
        date_precision: "month_day",
      }),
    );
    expect(creates[1]?.year).toBeUndefined();
  });
});

describe("historical lunar birthdays in the profile editor", () => {
  const legacy = {
    ...birthdate,
    calendar_type: "lunar",
    year: 1582,
    month: 10,
    day: 10,
    original_month: 9,
    original_day: 14,
  };

  it("retains an unchanged date when the source year cannot be recovered", () => {
    const [draft] = importantDatesToDrafts([legacy]);
    expect(draft.calendarDate).toEqual({
      calendarType: "lunar",
      datePrecision: "full",
      year: null,
      month: 9,
      day: 14,
    });
    expect(areImportantDateDraftsValid([draft], [draft])).toBe(true);
    expect(buildImportantDateChanges([draft], [draft])).toEqual({
      create: [],
      update: [],
      delete: [],
    });
    expect(areImportantDateDraftsValid([draft])).toBe(false);
    for (const edit of [
      { id: undefined },
      { id: anniversary.id },
      { label: "Other" },
      { remind_me: false },
      { contact_important_date_type_id: undefined },
      { calendarDate: { ...draft.calendarDate!, day: 15 } },
      { calendarDate: undefined },
    ]) {
      expect(
        areImportantDateDraftsValid([{ ...draft, ...edit }], [draft]),
      ).toBe(false);
    }
    expect(
      areImportantDateDraftsValid(
        [draft, createEmptyImportantDateDraft()],
        [draft],
      ),
    ).toBe(false);
    const corrected = {
      ...draft,
      calendarDate: { ...draft.calendarDate!, year: 2025 },
    };
    expect(areImportantDateDraftsValid([corrected], [draft])).toBe(true);
    expect(
      buildImportantDateChanges([draft], [corrected]).update,
    ).toMatchObject([
      {
        id: legacy.id,
        important_date: {
          original_year: 2025,
          original_month: 9,
          original_day: 14,
        },
      },
    ]);
  });

  it("requires an invalid lunar day to be corrected before writing it", () => {
    const invalid = {
      ...legacy,
      year: 2000,
      month: 3,
      day: 5,
      original_month: 1,
      original_day: 31,
    };
    const [draft] = importantDatesToDrafts([invalid]);
    expect(draft.calendarDate).toMatchObject({
      year: null,
      month: 1,
      day: 31,
      datePrecision: "month_day",
    });
    expect(areImportantDateDraftsValid([draft], [draft])).toBe(true);
    expect(
      areImportantDateDraftsValid([{ ...draft, remind_me: false }], [draft]),
    ).toBe(false);
    const corrected = {
      ...draft,
      calendarDate: { ...draft.calendarDate!, day: 30 },
    };
    expect(areImportantDateDraftsValid([corrected], [draft])).toBe(true);
    expect(
      buildImportantDateChanges([draft], [corrected]).update,
    ).toMatchObject([
      {
        id: invalid.id,
        important_date: { date_precision: "month_day", original_day: 30 },
      },
    ]);
  });
});
