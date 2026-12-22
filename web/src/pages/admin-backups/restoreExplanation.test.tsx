import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it } from "vitest";

import type { RestoreItem, RestoreJob, RestoreReportItem } from "@/api/v2/adminBackupRestore";
import { ENGLISH_APP_LOCALE, setAppLocale } from "@/lib/appLocale";

import { groupSectionItems } from "./restoreGroups";
import { ItemRow } from "./RestoreRows";
import { RestoreRun } from "./RestoreRun";

afterEach(cleanup);

/** Stands for the server's English, which only a page without known statuses shows. */
const SERVER_TEXT = "Written by the server.";
const ONE_STRICTER =
  "1 setting would widen access, so this server keeps its stricter current value.";

type Status = NonNullable<RestoreItem["settings"]>[number]["status"];

/** A page kept back, with `kept_stricter` as its first reason. */
function blockedPage(id: string, ...statuses: Status[]): RestoreItem {
  return {
    id,
    kind: "settings_page",
    label: id,
    status: "differs",
    selectable: false,
    reason: "kept_stricter",
    message: SERVER_TEXT,
    requires: [],
    restart_required: false,
    external_service: false,
    missing_blobs: [],
    settings: statuses.map((status, position) => ({
      key: `${id}.${position}`,
      class: "portable",
      status,
      masked: false,
      backup_value: "a",
      current_value: "b",
      restart_required: false,
    })),
  };
}

function openRow(item: RestoreItem) {
  render(
    <ItemRow
      sectionId="settings"
      item={item}
      checked={false}
      onToggle={() => {}}
      secondary={null}
    />,
  );
  fireEvent.click(screen.getByRole("button"));
}

function showReport(item: Partial<RestoreReportItem>) {
  const job = {
    id: "1",
    terminal: true,
    state: "completed",
    backup_restore_result: {
      counts: { restored: 1, unchanged: 0, left_out: 0, failed: 0 },
      items: [
        {
          section: "settings",
          id: "email",
          kind: "settings_page",
          label: "Email",
          outcome: "restored",
          message: SERVER_TEXT,
          restart_required: false,
          restart_keys: [],
          notes: ["A server note."],
          missing_blobs: [],
          ...item,
        },
      ],
    },
  } as unknown as RestoreJob;
  render(
    <MemoryRouter>
      <RestoreRun
        job={job}
        backups={[]}
        active={undefined}
        onCancel={() => {}}
        cancelPending={false}
        onChooseAgain={() => {}}
      />
    </MemoryRouter>,
  );
}

describe("a settings page's opened row", () => {
  it("counts the settings behind each reason instead of showing the server's text", () => {
    openRow(
      blockedPage(
        "sign-in",
        "kept_stricter",
        "managed_by_environment",
        "managed_by_environment",
        "on_this_server",
      ),
    );
    expect(screen.queryByText(SERVER_TEXT)).toBeNull();
    screen.getByText(ONE_STRICTER);
    screen.getByText(/^2 settings keep their current values/);
  });

  it("keeps the server's text when it doesn't know a status", () => {
    openRow(blockedPage("sign-in", "kept_stricter", "from_a_newer_server" as Status));
    screen.getByText(SERVER_TEXT);
  });
});

it("groups a page kept back for several reasons apart from pages with its first reason", () => {
  const mixed = blockedPage("mixed", "kept_stricter", "managed_by_environment");
  const unknown = blockedPage("unknown", "kept_stricter", "from_a_newer_server" as Status);
  const single = blockedPage("single", "kept_stricter");
  const { blocked } = groupSectionItems([single, mixed, unknown]);
  expect(blocked).toHaveLength(2);
  const general = blocked.find((group) => group.items[0] === mixed);
  expect(general?.items).toEqual([mixed, unknown]);
  expect(general?.title).not.toContain("widen access");
});

describe("a settings page in the report", () => {
  it("names what was restored and cleared, and counts what was left out", () => {
    showReport({
      settings: [
        { key: "email.enabled", status: "cleared" },
        { key: "email.from_name", status: "kept_stricter" },
        { key: "email.smtp_host", status: "restored" },
        { key: "email.smtp_password", status: "cleared" },
        { key: "email.smtp_port", status: "restored" },
      ],
    });
    expect(screen.queryByText(SERVER_TEXT)).toBeNull();
    expect(screen.queryByText("A server note.")).toBeNull();
    screen.getByText("Restored: email.smtp_host, email.smtp_port.");
    screen.getByText(/were cleared or turned off .*: email\.enabled, email\.smtp_password\.$/);
    screen.getByText(ONE_STRICTER);
  });

  it("separates setting keys in a language whose lists have no separator", () => {
    setAppLocale({ ...ENGLISH_APP_LOCALE, language: "zh-Hans" });
    try {
      showReport({
        settings: [
          { key: "email.smtp_host", status: "restored" },
          { key: "email.smtp_port", status: "restored" },
        ],
      });
      screen.getByText(/email\.smtp_host, email\.smtp_port/);
    } finally {
      setAppLocale(ENGLISH_APP_LOCALE);
    }
  });

  it("gives the reason alone for a page that changed during the restore", () => {
    showReport({ outcome: "left_out", reason: "changed_since_preview", notes: [] });
    screen.getByText(/^This server changed after the preview/);
    expect(screen.queryByText(SERVER_TEXT)).toBeNull();
  });

  it("keeps what the server says changed about an account", () => {
    showReport({
      section: "users",
      kind: "account",
      outcome: "left_out",
      reason: "changed_since_preview",
      notes: [],
    });
    screen.getByText(/^This server changed after the preview/);
    screen.getByText(SERVER_TEXT);
  });

  it("keeps the server's text of an older report, which has no setting outcomes", () => {
    showReport({});
    screen.getByText(SERVER_TEXT);
    screen.getByText("A server note.");
  });
});
