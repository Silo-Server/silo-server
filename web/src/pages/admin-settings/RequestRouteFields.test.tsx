import { useState } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { DestinationOverrides } from "./RequestRouteFields";

it("edits route-only profile and folder overrides without a connection schema", () => {
  const save = vi.fn();
  function Editor() {
    const [values, setValues] = useState<Record<string, unknown>>({ radarr_server_id: "0" });
    return (
      <DestinationOverrides
        sectionId="standard"
        server={{ id: "movies", name: "Seerr", base_url: "", enabled: true }}
        installations={[]}
        allowedFields={["profile_id", "root_folder", "radarr_server_id"]}
        routeControls={[
          { key: "profile_id", control: "NUMBER", label: "Quality profile" },
          { key: "root_folder", control: "TEXT", label: "Root folder" },
          {
            key: "radarr_server_id",
            control: "SELECT",
            label: "Radarr server",
            dynamic_options: true,
            options: [{ value: "0", label: "Movies" }],
          },
        ]}
        overrides={values}
        onChange={(next) => {
          save(next);
          setValues(next);
        }}
        errors={{}}
        errorPrefix="actions.0"
      />
    );
  }
  render(
    <QueryClientProvider client={new QueryClient()}>
      <Editor />
    </QueryClientProvider>,
  );
  const profile = screen.getByRole("spinbutton", { name: "Quality profile" });
  expect(screen.getByRole("combobox", { name: "Radarr server" }).textContent).toContain("Movies");
  fireEvent.change(profile, { target: { value: "3" } });
  fireEvent.change(screen.getByRole("textbox", { name: "Root folder" }), {
    target: { value: "/films" },
  });
  expect(save).toHaveBeenLastCalledWith({
    radarr_server_id: "0",
    profile_id: 3,
    root_folder: "/films",
  });
  fireEvent.change(profile, { target: { value: "" } });
  expect(save).toHaveBeenLastCalledWith({ radarr_server_id: "0", root_folder: "/films" });
});
