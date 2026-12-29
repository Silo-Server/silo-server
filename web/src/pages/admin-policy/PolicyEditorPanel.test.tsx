// @vitest-environment jsdom

import { act, cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

interface MockCodeMirrorProps {
  value: string;
  onChange?: (value: string) => void;
  "aria-label"?: string;
}

vi.mock("@uiw/react-codemirror", () => ({
  default: ({ value, onChange, "aria-label": ariaLabel }: MockCodeMirrorProps) => (
    <textarea
      aria-label={ariaLabel ?? "Rego policy source"}
      value={value}
      onChange={(event) => onChange?.(event.target.value)}
    />
  ),
}));

import type { PolicySnapshot } from "@/api/adminPolicy";
import { adminKeys } from "@/hooks/queries/keys";

import { PolicyEditorPanel } from "./PolicyEditorPanel";
import {
  installPolicyStorageMocks,
  jsonResponse,
  renderWithPolicyProviders,
} from "./policyTestUtils";
const LIVE_V3_SOURCE = "package silo_custom.scope\n\nlive_three if {\n  input\n}\n";

function documentWithLiveV3(): PolicySnapshot {
  return {
    etag: '"revision-2"',
    id: "1",
    domain: "scope",
    name: "Scope limits",
    enabled: true,
    active_version_id: "11",
    active_version: {
      id: "11",
      document_id: "1",
      version_number: 3,
      source_sha256: "def",
      compiled_ok: true,
      compile_error: null,
      created_by_user_id: null,
      comment: null,
      created_at: "2026-07-02T13:00:00Z",
      source: LIVE_V3_SOURCE,
    },
    created_at: "2026-07-02T12:00:00Z",
    updated_at: "2026-07-02T13:00:00Z",
  };
}

function regoTextarea() {
  return screen.getByLabelText("Rego policy source") as HTMLTextAreaElement;
}

function lifecycleServer({ invalid = false, holdSave = false, holdValidate = false } = {}) {
  let revision = 1;
  let activateFails = true;
  let releaseSave: (() => void) | undefined;
  let releaseValidate: (() => void) | undefined;
  const mutationCalls: Array<{ body: Record<string, unknown>; etag: string | null }> = [];
  const saved = {
    id: "95",
    document_id: "1",
    version_number: 3,
    source_sha256: "saved",
    compiled_ok: !invalid,
    compile_error: invalid ? "Unsafe variable" : null,
    created_by_user_id: null,
    comment: null,
    created_at: "2026-09-05T00:00:00.000Z",
    source: "draft one",
  };
  const fetchMock = vi.fn<typeof fetch>(async (input, init) => {
    const url = String(input);
    if (url.endsWith("/validate")) {
      if (holdValidate)
        await new Promise<void>((resolve) => {
          releaseValidate = resolve;
        });
      return jsonResponse({ compiled_ok: true, errors: [] });
    }
    if (url.endsWith("/versions") && init?.method === "POST") {
      if (holdSave)
        await new Promise<void>((resolve) => {
          releaseSave = resolve;
        });
      revision = 2;
      return jsonResponse(saved, 201);
    }
    if (url.endsWith("/active-version")) {
      mutationCalls.push({
        body: JSON.parse(String(init?.body)),
        etag: new Headers(init?.headers).get("If-Match"),
      });
      if (activateFails)
        return jsonResponse(
          {
            type: "https://siloserver.org/docs/api/v2/problems/precondition_failed",
            title: "Precondition failed",
            status: 412,
            detail: "Changed",
          },
          412,
          '"revision-3"',
        );
      return jsonResponse({
        persisted: true,
        persisted_generation: 8,
        document: { ...documentWithLiveV3(), active_version_id: "95" },
        application: { local_applied: false, loaded_generation: 7, publication_failed: true },
      });
    }
    if (url.includes("/versions?")) return jsonResponse({ items: [], page: { has_more: false } });
    if (url.endsWith("/documents/1"))
      return jsonResponse(documentWithLiveV3(), 200, `"revision-${revision}"`);
    throw new Error(url);
  });
  vi.stubGlobal("fetch", fetchMock);
  return {
    fetchMock,
    mutationCalls,
    newer: () => {
      revision = 3;
    },
    succeed: () => {
      activateFails = false;
    },
    releaseSave: () => releaseSave?.(),
    releaseValidate: () => releaseValidate?.(),
  };
}
async function prepareSavedDraft() {
  await screen.findByText("Scope limits");
  fireEvent.change(regoTextarea(), { target: { value: "draft one" } });
  fireEvent.click(screen.getByRole("button", { name: /^Validate draft$/ }));
  fireEvent.click(await screen.findByRole("button", { name: "Save as version" }));
}
async function adoptCurrentRevision() {
  fireEvent.click(screen.getByRole("button", { name: "Review current policy" }));
  fireEvent.click(
    await screen.findByRole("button", { name: "Use this revision and keep my draft" }),
  );
}
describe("policy lifecycle revision ownership", () => {
  beforeEach(() => installPolicyStorageMocks());
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });
  it("requires explicit post-save adoption, keeps the captured guard after refetch and412, and reports persisted reload failure", async () => {
    const server = lifecycleServer();
    const { client } = renderWithPolicyProviders(
      <PolicyEditorPanel documentId="1" domains={["scope"]} />,
    );
    await prepareSavedDraft();
    expect(await screen.findByText(/Saved v3\. Review/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Activate v3" })).toBeDisabled();
    await adoptCurrentRevision();
    server.newer();
    act(() =>
      client.setQueryData(adminKeys.policyDocument("1"), {
        ...documentWithLiveV3(),
        etag: '"revision-3"',
      }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Activate v3" }));
    fireEvent.click(await screen.findByRole("button", { name: "Confirm activation" }));
    expect(
      await screen.findByText(/Your draft and original revision are kept/),
    ).toBeInTheDocument();
    expect(regoTextarea().value).toBe("draft one");
    expect(server.mutationCalls).toEqual([{ body: { version_id: "95" }, etag: '"revision-2"' }]);
    await adoptCurrentRevision();
    expect(server.mutationCalls).toHaveLength(1);
    server.succeed();
    fireEvent.click(screen.getByRole("button", { name: "Activate v3" }));
    fireEvent.click(await screen.findByRole("button", { name: "Confirm activation" }));
    expect(
      await screen.findByText(/Policy change saved at generation 8.*could not reload/),
    ).toBeInTheDocument();
    expect(regoTextarea().value).toBe("draft one");
    expect(server.mutationCalls[1]?.etag).toBe('"revision-3"');
    expect(server.mutationCalls).toHaveLength(2);
  });
  it("does not label later edits as the source saved by an in-flight append", async () => {
    const server = lifecycleServer({ holdSave: true });
    renderWithPolicyProviders(<PolicyEditorPanel documentId="1" domains={["scope"]} />);
    await prepareSavedDraft();
    await waitFor(() =>
      expect(
        server.fetchMock.mock.calls.some(
          ([url, init]) => String(url).endsWith("/versions") && init?.method === "POST",
        ),
      ).toBe(true),
    );
    fireEvent.change(regoTextarea(), { target: { value: "later unsaved edit" } });
    act(() => server.releaseSave());
    expect(await screen.findByText(/Saved v3\. Review/)).toBeInTheDocument();
    expect(regoTextarea().value).toBe("later unsaved edit");
    expect(screen.queryByRole("button", { name: "Activate v3" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Validate draft" })).toBeInTheDocument();
  });
});
