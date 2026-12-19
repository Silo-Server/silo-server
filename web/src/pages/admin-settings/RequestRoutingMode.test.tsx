import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";

import { StandardRoutingSummary } from "./RequestRoutingMode";

it.each([
  { config: { supports_4k: true }, expected: "4K versions → Server" },
  { config: { supports_4k: false }, expected: "4K versions not sent" },
  { config: { service_kind: "radarr" }, expected: "4K versions not sent" },
  // A 4K switch that was never saved: Seerr treats it as off.
  { config: {}, expected: "4K versions not sent" },
])("reports the Standard 4K destination for $config", ({ config, expected }) => {
  render(
    <StandardRoutingSummary
      routing={{
        mode: "standard",
        etag: "",
        standard: [{ media_type: "movie", hd_integration_id: "1" }],
      }}
      servers={[{ id: "1", name: "Server", enabled: true, base_url: "", plugin_config: config }]}
      routes={[]}
    />,
  );
  expect(screen.queryByText(/^4K versions/)?.textContent ?? null).toBe(expected);
});
