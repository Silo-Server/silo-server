import { expect, it } from "vitest";
import { t } from "@/i18n";
import { sessionProfileLabel } from "./adminSessionProfile";

it.each([
  ["a profile's name", { profile_name: "Sam", profile_id: "p1" }, "Sam"],
  ["the ID of a profile without a name", { profile_name: " ", profile_id: "p1" }, "p1"],
  [
    "a guest and their host",
    { profile_name: "Alex", profile_id: "guest:1", watch_party_guest: true },
    "Alex · guest of sam",
  ],
  [
    "a guest whose name is gone, without their ID",
    { profile_name: "", profile_id: "guest:1", watch_party_guest: true },
    "Guest · guest of sam",
  ],
])("names %s", (_name, session, label) => {
  expect(sessionProfileLabel(t, { user_id: 1, username: "sam", ...session })).toBe(label);
});
