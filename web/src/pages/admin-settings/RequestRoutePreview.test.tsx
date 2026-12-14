import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { RoutePreviewResult } from "./RequestRoutePreview";

it("shows optional omissions separately from orders and hides incompatible legacy traces", () => {
  render(
    <RoutePreviewResult
      mediaType="movie"
      routes={[]}
      servers={[]}
      installations={[]}
      names={{}}
      preview={{
        facts: {
          anime: false,
          company_ids: [],
          genre_ids: [],
          keyword_ids: [],
          network_ids: [],
          origin_countries: [],
        },
        jobs: [
          { integration_id: "primary", integration_name: "Desk", variant: "Original", quality: "" },
        ],
        omissions: [
          { integration_id: "extra", variant: "French dub", reason: "No dubbed release." },
        ],
        tiers: [],
        rules: [
          {
            enabled: true,
            hd: "sends",
            uhd: "passes",
            is_fallback: false,
            route_id: "test",
            route_name: "Legacy output",
            unmet_conditions: [],
          },
        ],
      }}
    />,
  );
  expect(screen.getByText(/French dub/).closest("li")).toHaveTextContent("No dubbed release.");
  expect(screen.getByText(/Original/).closest("li")).not.toHaveTextContent("No dubbed release.");
  expect(screen.queryByText(/Legacy output/)).not.toBeInTheDocument();
});
