import { beforeEach, describe, expect, it, vi } from "vitest";

import type { AdminTvChannel, Guarded } from "@/api/v2/adminTv";
import { v2 } from "@/api/v2/request";
import { v2Problem } from "@/api/v2/problems.test-support";

import { reply, TEST_AUTHORITY, tvChannel } from "./adminTv.test-support";
import { ChannelSaveError, saveChannel } from "./channelSave";
import { channelCreateBody, newChannelDetails } from "./tvDrafts";

vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  isCapturedProfileAuthorityActive: () => true,
}));

const CREATE = "POST /api/v2/admin/tv/channels";
const PATCH = "PATCH /api/v2/admin/tv/channels/{channel_id}";
const RULE = "PUT /api/v2/admin/tv/channels/{channel_id}/schedule-rule";
const LOGO = "PUT /api/v2/admin/tv/channels/{channel_id}/logo";
const NO_LOGO = "DELETE /api/v2/admin/tv/channels/{channel_id}/logo";
const SCREEN_LOGO = "PUT /api/v2/admin/tv/channels/{channel_id}/on-screen-logo";
const READ = "GET /api/v2/admin/tv/channels/{channel_id}";
const MEMBERSHIPS = "PUT /api/v2/admin/tv/channels/{channel_id}/collections";

const rule = {
  filter: { media_scope: "video" as const, library_ids: ["3"] },
  ordering: "shuffle" as const,
};
const guarded = (etag: string): Guarded<AdminTvChannel> => ({
  value: tvChannel({ etag }),
  etag,
  profileContext: TEST_AUTHORITY,
});

/** Each write answers the channel under the next validator; `refuse` makes one fail. */
function serve(refuse: Partial<Record<string, unknown>> = {}) {
  let version = 1;
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (Object.hasOwn(refuse, op)) return Promise.reject(refuse[op]);
    const etag = `"c${++version}"`;
    const channel = tvChannel({ etag });
    if (op === CREATE)
      return reply(options, {
        ...tvChannel({ id: "9", etag: '"new"' }),
        warnings: ["schedule_not_built"],
        number_in_use: true,
        number_used_by: [{ id: "2", name: "Noir" }],
      });
    if (op === MEMBERSHIPS) return reply(options, tvChannel({ etag, collection_ids: ["4"] }));
    if (op === PATCH)
      return reply(
        options,
        { ...channel, warnings: [], number_in_use: false, number_used_by: [] },
        { ETag: etag },
      );
    if (op === RULE)
      return reply(options, { channel, warnings: ["selector_truncated"] }, { ETag: etag });
    if (op === LOGO || op === READ) return reply(options, channel, { ETag: etag });
    if (op === NO_LOGO) return reply(options, undefined);
    throw new Error(op);
  }) as never);
}
const sent = () =>
  vi.mocked(v2).mock.calls.map(([op, options]) => ({
    op,
    ifMatch: (options as { headers?: Record<string, string> }).headers?.["If-Match"],
  }));

beforeEach(() => {
  vi.mocked(v2).mockReset();
});

describe("one save of the builder", () => {
  it("writes details, rule and logo in turn, each under the validator the last one answered", async () => {
    serve();
    const landed: unknown[] = [];
    const saved = await saveChannel(
      guarded('"c1"'),
      { patch: { name: "New" }, rule, logo: new Blob(["x"]) },
      TEST_AUTHORITY,
      (_channel, step, warnings) => landed.push([step, warnings]),
    );

    expect(sent()).toEqual([
      { op: PATCH, ifMatch: '"c1"' },
      { op: RULE, ifMatch: '"c2"' },
      { op: LOGO, ifMatch: '"c3"' },
    ]);
    expect(landed).toEqual([
      ["details", []],
      ["rule", ["selector_truncated"]],
      ["logo", ["selector_truncated"]],
    ]);
    expect(saved.etag).toBe('"c4"');
  });

  it.each([false, true])(
    "only enables an edited copy after its rule is accepted (refused: %s)",
    async (refused) => {
      serve(refused ? { [RULE]: v2Problem(422, "validation_failed", "bad rule") } : {});
      const copy = guarded('"c1"');
      copy.value.enabled = false;
      const save = saveChannel(copy, { patch: { enabled: true }, rule }, TEST_AUTHORITY, () => {});
      if (refused) {
        await expect(save).rejects.toMatchObject({ step: "rule" });
        expect(sent()).toEqual([{ op: RULE, ifMatch: '"c1"' }]);
      } else {
        await save;
        expect(sent()).toEqual([
          { op: RULE, ifMatch: '"c1"' },
          { op: PATCH, ifMatch: '"c2"' },
        ]);
      }
    },
  );

  it("creates a channel with its rule and collections in one request, and passes on what it said", async () => {
    serve();
    const said: string[] = [];
    const saved = await saveChannel(
      null,
      { create: { name: "Sci-Fi", schedule_rule: rule, collection_ids: ["4"] } },
      TEST_AUTHORITY,
      (_channel, _step, warnings) => said.push(...warnings),
    );

    expect(sent().map((call) => call.op)).toEqual([CREATE]);
    expect(saved.etag).toBe('"new"');
    expect(said).toEqual(["schedule_not_built"]);
  });

  it("saves an existing channel's collections after its rule, with no validator of their own", async () => {
    serve();
    const landed: string[] = [];
    await saveChannel(
      guarded('"c1"'),
      { rule, collections: { add: ["4"], remove: [] } },
      TEST_AUTHORITY,
      (_c, step) => landed.push(step),
    );
    // The set is read again just before it is written.
    expect(sent()).toEqual([
      { op: RULE, ifMatch: '"c1"' },
      { op: READ, ifMatch: undefined },
      { op: MEMBERSHIPS, ifMatch: undefined },
    ]);
    expect(landed).toEqual(["rule", "collections"]);
  });

  it("skips what did not change", async () => {
    serve();
    await saveChannel(guarded('"c1"'), { patch: {}, rule }, TEST_AUTHORITY, () => {});
    expect(sent().map((call) => call.op)).toEqual([RULE]);
  });

  it("stops at the write that is refused, with what landed before it reported", async () => {
    serve({ [RULE]: v2Problem(422, "validation_failed", "bad rule") });
    const landed: Guarded<AdminTvChannel>[] = [];
    const save = saveChannel(
      guarded('"c1"'),
      { patch: { name: "New" }, rule, logo: new Blob(["x"]) },
      TEST_AUTHORITY,
      (channel) => landed.push(channel),
    );

    await expect(save).rejects.toMatchObject({ step: "rule", unread: false });
    // The details are saved; the page holds their validator for the next try.
    expect(landed.map((channel) => channel.etag)).toEqual(['"c2"']);
    expect(sent().map((call) => call.op)).toEqual([PATCH, RULE]);
  });

  it("reads the channel again after removing its logo, for the next validator", async () => {
    serve();
    const saved = await saveChannel(guarded('"c1"'), { logo: "remove" }, TEST_AUTHORITY, () => {});
    expect(sent().map((call) => call.op)).toEqual([NO_LOGO, READ]);
    expect(saved.etag).toBe('"c3"');
  });

  it("does not replace an on-screen image another admin changed while the logo was removed", async () => {
    serve();
    const answer = vi.mocked(v2).getMockImplementation()!;
    vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
      if (op === READ) {
        const theirs = tvChannel({ etag: '"theirs"', on_screen_logo_url: "/on-screen/theirs" });
        return reply(options, theirs, { ETag: '"theirs"' });
      }
      if (op === SCREEN_LOGO)
        return Promise.reject(v2Problem(412, "precondition_failed", "changed"));
      return (answer as (op: string, options: unknown) => unknown)(op, options);
    }) as never);
    const start = {
      ...guarded('"c1"'),
      value: tvChannel({ logo_url: "/logo.webp", on_screen_logo_url: "/on-screen/first" }),
    };
    const save = saveChannel(
      start,
      { logo: "remove", screenLogo: new Blob(["x"]) },
      TEST_AUTHORITY,
      () => {},
    );
    await expect(save).rejects.toMatchObject({ step: "screenLogo" });
    // Not under the validator of their image, which the server would take.
    expect(sent().at(-1)).toEqual({ op: SCREEN_LOGO, ifMatch: '"c1"' });
  });

  it("says the logo is gone when only that read fails", async () => {
    serve({ [READ]: new Error("offline") });
    const landed: Guarded<AdminTvChannel>[] = [];
    const save = saveChannel(
      { ...guarded('"c1"'), value: tvChannel({ logo_url: "/logo.webp" }) },
      { logo: "remove" },
      TEST_AUTHORITY,
      (channel) => landed.push(channel),
    );

    const failure = await save.catch((error: unknown) => error);
    expect(failure).toBeInstanceOf(ChannelSaveError);
    expect(failure).toMatchObject({ step: "logo", unread: true });
    expect(landed.at(-1)?.value.logo_url).toBeUndefined();
  });
});

describe("a new channel's identity", () => {
  it("sends what is filled in and leaves out what is empty", () => {
    const details = { ...newChannelDetails("11"), name: "  Sci-Fi  ", rating: "PG-13" };
    expect(channelCreateBody(details)).toEqual({
      name: "Sci-Fi",
      number: "11",
      content_rating: "PG-13",
      enabled: true,
      guide_min_duration_seconds: 300,
    });
  });
});
