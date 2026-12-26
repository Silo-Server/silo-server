import type { MessageKey, Translate } from "@/i18n";

// Where a field that is not overridden gets its value. Only a grouped account
// inherits; an admin gets the server's admin defaults (full access) and an
// account outside every group the no-group defaults, so their fields name that
// source instead of a group.
export type PolicyDefaultSource = "group" | "admin" | "server";

/** What a field says of its default, by where that comes from. */
export const DEFAULT_SOURCE_TEXT: Record<
  PolicyDefaultSource,
  {
    value: MessageKey;
    unknown: MessageKey;
    allLibraries: MessageKey;
    limitHelp: MessageKey;
    limitHelpMin: MessageKey;
    quality: MessageKey;
  }
> = {
  group: {
    value: "web.profiles.userPolicy.groupValue",
    unknown: "web.profiles.userPolicy.groupUnknown",
    allLibraries: "web.profiles.userPolicy.groupAllLibraries",
    limitHelp: "web.profiles.userPolicy.groupLimitHelp",
    limitHelpMin: "web.profiles.userPolicy.groupLimitHelpMin",
    quality: "web.profiles.userPolicy.groupQuality",
  },
  admin: {
    value: "web.profiles.userPolicy.adminValue",
    unknown: "web.profiles.userPolicy.adminDefault",
    allLibraries: "web.profiles.userPolicy.adminDefault",
    limitHelp: "web.profiles.userPolicy.adminLimitHelp",
    limitHelpMin: "web.profiles.userPolicy.adminLimitHelpMin",
    quality: "web.profiles.userPolicy.adminQuality",
  },
  server: {
    value: "web.profiles.userPolicy.serverValue",
    unknown: "web.profiles.userPolicy.serverDefault",
    allLibraries: "web.profiles.userPolicy.serverDefault",
    limitHelp: "web.profiles.userPolicy.serverLimitHelp",
    limitHelpMin: "web.profiles.userPolicy.serverLimitHelpMin",
    quality: "web.profiles.userPolicy.serverQuality",
  },
};

export function defaultHint(
  t: Translate,
  source: PolicyDefaultSource,
  effectiveText: string | undefined,
): string {
  const text = DEFAULT_SOURCE_TEXT[source];
  return effectiveText === undefined ? t(text.unknown) : t(text.value, { value: effectiveText });
}
