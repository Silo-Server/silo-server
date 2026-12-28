import { describe, expect, it } from "vitest";

import type { AutoscanScanSourceDescriptor } from "@/api/types";
import { pollSource } from "@/test/autoscanServer";

import { draftFromSource, editedSourceBody, sourceUpdateBody } from "./sourceForm";

const descriptor: AutoscanScanSourceDescriptor = {
  delivery_modes: ["poll"],
  connection: "optional",
};

describe("sourceUpdateBody", () => {
  it("resends every stored field so a PUT clears nothing", () => {
    const source = pollSource({ label: "TV", poll_interval_seconds: 900 });
    expect(sourceUpdateBody(source, { enabled: false })).toEqual({
      connection_id: "conn-sonarr",
      enabled: false,
      delivery_mode: "poll",
      poll_interval_seconds: 900,
      path_rewrites: [{ from: "/data/tv", to: "/mnt/media/tv" }],
      source_config: { lookback: "24h" },
      label: "TV",
    });
  });
});

describe("editedSourceBody", () => {
  it("sends the stored config back when the config was not edited", () => {
    // Saving rebuilds the config from the form, which fills in declared
    // defaults. Sending that for a label change would make the server
    // restart the source's poll marker from now.
    const source = pollSource();
    const draft = { ...draftFromSource(source, descriptor), label: "Renamed", intervalStr: "1200" };
    expect(
      editedSourceBody(source, draft, { lookback: "24h", window: "7d" }).source_config,
    ).toEqual(source.source_config);
  });
});
