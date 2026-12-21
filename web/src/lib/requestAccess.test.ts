import { expect, it } from "vitest";
import { requestLimitBody, requestLimitChanges, requestLimitDraft } from "./requestAccess";

it("keeps an explicit denial separate from inheriting access when editing request limits", () => {
  const base = requestLimitDraft({
    limit_mode: "inherit",
    approval_mode: "inherit",
    version_policy: { uhd: { allowed: false, require_approval: true } },
  });
  const edited = { ...base, version_policy: { uhd: { require_approval: true } } };
  expect(requestLimitChanges(edited, base)).toBe(1);
  expect(requestLimitBody(base).version_policy).toEqual({
    uhd: { allowed: false, require_approval: true },
  });
  expect(requestLimitBody(edited).version_policy).toEqual({ uhd: { require_approval: true } });
  expect(requestLimitBody({ ...base, version_policy: {} }).version_policy).toEqual({});
  const resultRule = { results: { dub: { allowed: false } } };
  const result = { ...base, version_policy: resultRule };
  const cleared = { ...base, version_policy: { results: {} } };
  expect(requestLimitChanges(cleared, result)).toBe(1);
  expect(requestLimitBody(cleared).version_policy).toEqual({ results: {} });
});
