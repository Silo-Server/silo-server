// @vitest-environment jsdom

import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { PluginConfigCheckResponse, PluginConfigSchema } from "@/api/types";

import { PluginConfigForm } from "./PluginConfigForm";
import { field } from "./adminFormField.test-support";

const schema: PluginConfigSchema = {
  key: "radarr",
  title: "Radarr",
  json_schema:
    '{"type":"object","properties":{"url":{"type":"string"},"api_key":{"type":"string","writeOnly":true},"profile":{"type":"integer"}}}',
  required: false,
  check_before_save: true,
  destination_fields: ["url"],
  admin_form: {
    fields: [
      field("url", "Address", "TEXT"),
      field("api_key", "API key", "PASSWORD", { secret: true }),
      // The server sends an empty list for a field without conditions.
      field("profile", "Quality profile", "SELECT", { dynamic_options: true, show_when: [] }),
    ],
  },
};
const found: PluginConfigCheckResponse = {
  success: true,
  message: "Connection successful.",
  options: { profile: [{ value: "4", label: "HD-1080p" }] },
};
const check = () => screen.getByRole("button", { name: "Check connection" });
const saveButton = () => screen.queryByRole("button", { name: "Save config" });

beforeEach(() => {
  Element.prototype.scrollIntoView = vi.fn();
  Element.prototype.hasPointerCapture = vi.fn(() => false);
});

describe("PluginConfigForm with live choices", () => {
  it("asks for the connection first, then offers what the server has", async () => {
    const onSave = vi.fn().mockResolvedValue({ profile: "Choose a quality profile." });
    const onTest = vi.fn().mockResolvedValue(found);
    render(<PluginConfigForm schema={schema} onSave={onSave} onTest={onTest} />);

    expect(onTest).not.toHaveBeenCalled();
    expect(screen.queryByText("Quality profile")).toBeNull();
    expect(saveButton()).toBeNull();

    await userEvent.type(screen.getByLabelText("Address"), "http://one");
    await userEvent.type(screen.getByLabelText("API key"), "k");
    await userEvent.click(check());
    await userEvent.click(await screen.findByRole("combobox", { name: "Quality profile" }));
    expect(screen.getByRole("option", { name: "HD-1080p" })).toBeInTheDocument();
    await userEvent.keyboard("{Escape}");

    // A refused save says so at the field, until the field changes.
    await userEvent.click(saveButton()!);
    expect(await screen.findByText("Choose a quality profile.")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("combobox", { name: "Quality profile" }));
    await userEvent.click(screen.getByRole("option", { name: "HD-1080p" }));
    expect(screen.queryByText("Choose a quality profile.")).toBeNull();
    await userEvent.click(saveButton()!);
    expect(onSave).toHaveBeenLastCalledWith(
      "radarr",
      { url: "http://one", api_key: "k", profile: 4 },
      [],
    );
  });

  it("loads the choices of saved settings once, and drops them for another address", async () => {
    const onTest = vi.fn().mockResolvedValue(found);
    render(
      <PluginConfigForm
        schema={schema}
        value={{ url: "http://one", profile: 4 }}
        configuredSecrets={["api_key"]}
        onSave={vi.fn()}
        onTest={onTest}
      />,
    );
    expect(await screen.findByRole("combobox", { name: "Quality profile" })).toHaveTextContent(
      "HD-1080p",
    );
    expect(onTest).toHaveBeenCalledTimes(1);
    expect(document.querySelector("[data-nested]")).toBeNull();

    await userEvent.type(screen.getByLabelText("Address"), "2");
    expect(screen.queryByText("Quality profile")).toBeNull();
    expect(saveButton()).toBeNull();
  });

  it("ignores an answer about an address that has changed since", async () => {
    let answer: (result: PluginConfigCheckResponse) => void = () => {};
    const onTest = vi.fn(
      () => new Promise<PluginConfigCheckResponse>((resolve) => (answer = resolve)),
    );
    render(
      <PluginConfigForm
        schema={schema}
        value={{ url: "http://one", profile: 4 }}
        configuredSecrets={["api_key"]}
        onSave={vi.fn()}
        onTest={onTest}
      />,
    );
    await waitFor(() => expect(onTest).toHaveBeenCalledTimes(1));
    await userEvent.type(screen.getByLabelText("Address"), "2");
    answer(found);
    await Promise.resolve();
    expect(screen.queryByText("Connection successful.")).toBeNull();
    expect(screen.queryByText("Quality profile")).toBeNull();
  });
});
