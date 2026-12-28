import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setRefreshToken, setProfileId, setProfileToken } from "../client";
import {
  adminLogsSocketProtocols,
  buildAdminLogsSocketQuery,
  buildAdminLogsSocketUrl,
} from "./adminLogsSocket";

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("synthetic-admin");
  setRefreshToken("synthetic-refresh");
  setProfileId("profile-a");
  setProfileToken("pin-a");
});
afterEach(() => vi.unstubAllGlobals());

it("serializes only defined filters and never puts a credential in the URL", () => {
  expect(
    buildAdminLogsSocketQuery({ request_id: "req-1", component: "api", q: "", limit: 50 }),
  ).toBe("request_id=req-1&component=api&limit=50");
  expect(
    buildAdminLogsSocketUrl(
      "audit",
      { playback_session_id: "p-1", request_id: "req-9" },
      {
        protocol: "https:",
        host: "example.com",
      },
    ),
  ).toBe(
    "wss://example.com/api/v2/admin/logs/ws?stream=audit&playback_session_id=p-1&request_id=req-9",
  );
  expect(adminLogsSocketProtocols("abc")).toEqual(["silo.admin-logs.v2", "silo.ticket.abc"]);
});
