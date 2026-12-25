import { expect, it } from "vitest";

import type { LivePlanReason } from "@/components/tv/livePlaybackText";
import { t as format, type Translate } from "@/i18n";

import { liveReasonParts, liveReasonShort } from "./liveActivityText";
import { liveFailureText, liveReasonLabel } from "./liveTvText";

// The plain formatter, as the hook's translator for text with no markup.
const t = format as unknown as Translate;

it("names a session ended by a repeating clip, and one an administrator stopped", () => {
  expect(liveFailureText(t, "repeating_clip")).toBe("Source sent a repeating placeholder clip");
  expect(liveFailureText(t, "stopped_by_admin")).toBe("Stopped by an administrator");
});

it("names a start the playback policy denied", () => {
  expect(liveFailureText(t, "policy_denied")).toBe("Denied by server policy");
});

it("says why a channel in HEVC was refused", () => {
  expect(liveFailureText(t, "conversion_too_slow")).toBe("Server couldn’t transcode fast enough");
  expect(liveFailureText(t, "too_large_to_convert")).toBe(
    "Server cannot transcode 4K (HEVC players can still direct play)",
  );
});

it("tells a player without HEVC from one that didn't report HDR", () => {
  expect(liveReasonLabel(t, "hevc_not_given")).toBe(
    "Client didn’t report HEVC, or channel exceeds its limits",
  );
  expect(liveReasonLabel(t, "hevc_not_given", "not_hdr")).toBe(
    "HDR channel, client didn’t report HDR",
  );
});

it("puts a live channel's reasons in short labels, with no code of the server's in them", () => {
  const short = (code: LivePlanReason["code"], value?: string) =>
    liveReasonShort(t, liveReasonParts(t, { code, value }));
  expect(short("hevc_not_given", "not_declared")).toBe(
    "Client didn’t report HEVC, or channel exceeds its limits",
  );
  expect(short("hevc_not_given", "not_hdr")).toBe("HDR channel, client didn’t report HDR");
  expect(short("hdr", "hlg")).toBe("HDR tone-mapped to SDR: HLG");
  expect(short("reduced")).toBe("4K downscaled to 720p");
  expect(short("audio_gaps")).toBe("Audio converted for steady live playback");
  expect(short("copy_unsafe", "parameter_sets")).toBe(
    "Stream copy failed: Changing stream parameters",
  );
});
