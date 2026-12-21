import { useId, useRef } from "react";
import { RadioCardItem, RadioGroup } from "@/components/ui/radio-group";
import { useT, type MessageKey } from "@/i18n";
import { joinNames } from "@/lib/collections/nameList";
import {
  libraryChoiceOf,
  rowLibraryState,
  toggledLibraryIds,
  withLibraryChoice,
  type ChoiceLibrary,
  type LibraryChoiceMode,
  type LibraryChoiceProblem,
} from "@/lib/homeRows/libraryChoice";
import { cn } from "@/lib/utils";
import { LibraryCheckChips } from "../LibraryCheckChips";

const MODES: ReadonlyArray<{ mode: LibraryChoiceMode; label: MessageKey; hint: MessageKey }> = [
  {
    mode: "all",
    label: "web.home.addRow.params.allLibraries",
    hint: "web.home.addRow.libraryChoice.allHint",
  },
  {
    mode: "except",
    label: "web.home.addRow.libraryChoice.except",
    hint: "web.home.addRow.libraryChoice.exceptHint",
  },
  {
    mode: "only",
    label: "web.home.addRow.libraryChoice.only",
    hint: "web.home.addRow.libraryChoice.onlyHint",
  },
];

/**
 * Which libraries a Home row of titles uses: all of them, all but some, or
 * only some. Libraries the profile left out of Home can't be picked here; the
 * row keeps them in its choice, so they return with the Home setting.
 */
export function LibraryChoiceField({
  sectionType,
  config,
  onChange,
  libraries,
  homeExcluded,
  problem,
  withNextUp,
}: {
  sectionType: string;
  config: Record<string, unknown>;
  onChange: (config: Record<string, unknown>) => void;
  libraries: readonly ChoiceLibrary[];
  /** The libraries this profile left out of Home; none on the admin surface. */
  homeExcluded: readonly number[];
  /** Why the choice can't be saved yet. */
  problem: LibraryChoiceProblem | null;
  /** The separate Next Up row follows this row's choice. */
  withNextUp: boolean;
}) {
  const t = useT();
  const id = useId();
  const choice = libraryChoiceOf(config);
  // Arrow keys pass through every mode, so each keeps the libraries ticked in it.
  const ticked = useRef<Partial<Record<LibraryChoiceMode, number[]>>>({});

  function setMode(mode: LibraryChoiceMode) {
    ticked.current[choice.mode] = choice.library_ids;
    const library_ids = mode === "all" ? [] : (ticked.current[mode] ?? []);
    onChange(withLibraryChoice(config, { mode, library_ids }));
  }

  const state = rowLibraryState({ sectionType, config }, libraries, homeExcluded);
  const leftOut = libraries.filter((library) => homeExcluded.includes(library.id));
  const namesOf = (list: readonly ChoiceLibrary[]) => ({
    libraries: joinNames(list.map((library) => library.name)),
    count: list.length,
  });

  let help: string;
  let tone = "text-muted-foreground";
  if (problem) {
    tone = "text-destructive";
    help =
      problem === "pick-one"
        ? t("web.home.addRow.libraryChoice.pickOne")
        : t("web.home.addRow.libraryChoice.allLeftOut");
  } else if (
    !state.showing &&
    libraries.length > 0 &&
    (choice.mode !== "only" || choice.library_ids.length > 0)
  ) {
    tone = "text-warning";
    help =
      state.leftOutOfHome.length > 0
        ? t("web.home.addRow.libraryChoice.notForNow", namesOf(state.leftOutOfHome))
        : t("web.home.addRow.libraryChoice.unavailable");
  } else {
    help = [
      choice.mode === "except"
        ? choice.library_ids.length > 0
          ? t("web.home.addRow.libraryChoice.exceptHelp")
          : t("web.home.addRow.libraryChoice.exceptHelpEmpty")
        : "",
      withNextUp && choice.mode !== "all" ? t("web.home.addRow.libraryChoice.nextUp") : "",
      leftOut.length > 0 ? t("web.home.addRow.libraryChoice.homeNote", namesOf(leftOut)) : "",
    ]
      .filter(Boolean)
      .join(" ");
  }

  return (
    <div className="grid grid-cols-[minmax(0,1fr)] gap-2">
      <span id={`${id}-label`} className="text-sm font-medium">
        {t("web.home.addRow.libraries")}
      </span>
      <RadioGroup
        aria-labelledby={`${id}-label`}
        aria-describedby={`${id}-help`}
        value={choice.mode}
        onValueChange={(mode) => setMode(mode as LibraryChoiceMode)}
        className="gap-2.5 sm:grid-cols-3"
      >
        {MODES.map(({ mode, label, hint }) => (
          <RadioCardItem key={mode} value={mode} label={t(label)} hint={t(hint)} />
        ))}
      </RadioGroup>
      {choice.mode === "all" ? null : (
        <LibraryCheckChips
          className="mt-1"
          label={
            choice.mode === "except"
              ? t("web.home.addRow.libraryChoice.leaveOutLabel")
              : t("web.home.addRow.libraryChoice.showLabel")
          }
          describedBy={`${id}-help`}
          libraries={libraries}
          selectedIds={choice.library_ids}
          leavesOut={choice.mode === "except"}
          lockedIds={homeExcluded}
          lockedNote={t("web.home.addRow.libraryChoice.leftOut")}
          onToggle={(libraryId, on) =>
            onChange(
              withLibraryChoice(config, {
                mode: choice.mode,
                library_ids: toggledLibraryIds(choice.library_ids, libraryId, on),
              }),
            )
          }
        />
      )}
      {/* Always mounted, so a change of text is announced. */}
      <p
        id={`${id}-help`}
        aria-live="polite"
        className={cn("text-[0.8125rem] leading-relaxed empty:hidden", tone)}
      >
        {help}
      </p>
    </div>
  );
}
