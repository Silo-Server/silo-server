import { describe, expect, it } from "vitest";

import { SETTING_DEFINITIONS, type SettingKey } from "@/lib/settingsContract";
import {
  controlKindFor,
  getSettingDefinition,
  isStructuredSetting,
  optionsFor,
} from "@/lib/settingsDisplay";

describe("settings the admin screens edit inline", () => {
  it("sends an open string to the raw value editor", () => {
    // The time zone is a select in the contract, with no members to list.
    expect(isStructuredSetting(getSettingDefinition("tv.timezone"))).toBe(true);
    expect(isStructuredSetting(getSettingDefinition("tv.last_channel"))).toBe(true);
  });

  it("never renders a select that has nothing to choose", () => {
    const empty = (Object.keys(SETTING_DEFINITIONS) as SettingKey[]).filter((key) => {
      const definition = SETTING_DEFINITIONS[key];
      if (definition.persistence !== "remote" || isStructuredSetting(definition)) return false;
      const control = controlKindFor(definition);
      // A numeric select without members offers the bitrate ladder instead.
      const numeric = definition.type === "integer" || definition.type === "number";
      if (numeric || (control !== "select" && control !== "text")) return false;
      const stored = String(definition.defaultValue ?? "");
      return !optionsFor(definition, stored).some((option) => option.value !== "");
    });
    expect(empty).toEqual([]);
  });
});
