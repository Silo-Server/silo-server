import type { AdminAuthority } from "@/api/v2/adminAuthority";
import { withETag } from "@/api/v2/etag";
import type { components } from "@/api/v2/schema";
import type { PermissionSetting, RequestPermission } from "@/lib/requestPermissions";

type Schemas = components["schemas"];

/** Names a request system by its plugin. */
export type RequestSystemRef = Schemas["AdminRequestSystemRef"];
export type RequestSystemOption = Schemas["AdminRequestSystemOption"];
export type AdminRequestSystem = Omit<Schemas["AdminRequestSystem"], "active"> & {
  /** null while the built-in system runs. */
  active: RequestSystemRef | null;
  etag: string;
};
export type RequestPermissionCatalog = Schemas["AdminRequestPermissionCatalog"] & { etag: string };

/** What one scope says about a system's permissions, with the validator a save needs. */
export interface RequestPermissionSettings {
  settings: PermissionSetting[];
  etag: string;
}

export type RequestPermissionScope =
  | { kind: "server" }
  | { kind: "group"; id: number }
  | { kind: "account"; id: number };

export async function getAdminRequestSystem(): Promise<AdminRequestSystem> {
  const { body, etag } = await withETag("GET /api/v2/admin/request-system");
  return { ...body, etag };
}

export async function updateAdminRequestSystem(
  current: Pick<AdminRequestSystem, "etag">,
  change: Schemas["AdminRequestSystemInputBody"],
): Promise<AdminRequestSystem> {
  const { body, etag } = await withETag("PUT /api/v2/admin/request-system", {
    headers: { "If-Match": current.etag },
    body: change,
  });
  return { ...body, etag };
}

export async function getRequestPermissionCatalog(
  system: RequestSystemRef,
  profileContext?: AdminAuthority,
): Promise<RequestPermissionCatalog> {
  const { body, etag } = await withETag(
    "GET /api/v2/admin/request-permissions/{plugin_id}/{capability_id}",
    { path: { plugin_id: system.plugin_id, capability_id: system.capability_id }, profileContext },
  );
  return { ...body, etag };
}

/** Turns the plugin's suggestions into the server's settings, once. */
export async function acceptRequestPermissionSuggestions(
  catalog: Pick<RequestPermissionCatalog, "plugin_id" | "capability_id" | "etag">,
): Promise<RequestPermissionCatalog> {
  const { body, etag } = await withETag(
    "PUT /api/v2/admin/request-permissions/{plugin_id}/{capability_id}/suggestions",
    {
      path: { plugin_id: catalog.plugin_id, capability_id: catalog.capability_id },
      headers: { "If-Match": catalog.etag },
    },
  );
  return { ...body, etag };
}

export async function getRequestPermissionSettings(
  system: RequestSystemRef,
  scope: RequestPermissionScope,
  profileContext?: AdminAuthority,
): Promise<RequestPermissionSettings> {
  const path = { plugin_id: system.plugin_id, capability_id: system.capability_id };
  const { body, etag } =
    scope.kind === "server"
      ? await withETag(
          "GET /api/v2/admin/request-permissions/{plugin_id}/{capability_id}/settings/server",
          { path, profileContext },
        )
      : scope.kind === "group"
        ? await withETag(
            "GET /api/v2/admin/request-permissions/{plugin_id}/{capability_id}/settings/groups/{group_id}",
            { path: { ...path, group_id: String(scope.id) }, profileContext },
          )
        : await withETag(
            "GET /api/v2/admin/request-permissions/{plugin_id}/{capability_id}/settings/users/{user_id}",
            { path: { ...path, user_id: String(scope.id) }, profileContext },
          );
  return { settings: body.settings, etag };
}

export async function putRequestPermissionSettings(
  system: RequestSystemRef,
  scope: RequestPermissionScope,
  save: RequestPermissionSettings,
  profileContext?: AdminAuthority,
): Promise<RequestPermissionSettings> {
  const path = { plugin_id: system.plugin_id, capability_id: system.capability_id };
  const request = {
    headers: { "If-Match": save.etag },
    body: { settings: save.settings },
    profileContext,
  };
  const { body, etag } =
    scope.kind === "server"
      ? await withETag(
          "PUT /api/v2/admin/request-permissions/{plugin_id}/{capability_id}/settings/server",
          { ...request, path },
        )
      : scope.kind === "group"
        ? await withETag(
            "PUT /api/v2/admin/request-permissions/{plugin_id}/{capability_id}/settings/groups/{group_id}",
            { ...request, path: { ...path, group_id: String(scope.id) } },
          )
        : await withETag(
            "PUT /api/v2/admin/request-permissions/{plugin_id}/{capability_id}/settings/users/{user_id}",
            { ...request, path: { ...path, user_id: String(scope.id) } },
          );
  return { settings: body.settings, etag };
}

/** What a household set for one of its profiles, with the permissions it can narrow. */
export interface ProfileRequestPermissions extends RequestPermissionSettings {
  permissions: RequestPermission[];
}

export async function getProfileRequestPermissions(
  system: RequestSystemRef,
  profileID: string,
): Promise<ProfileRequestPermissions> {
  const { body, etag } = await withETag(
    "GET /api/v2/profiles/{id}/request-permissions/{plugin_id}/{capability_id}",
    {
      path: { id: profileID, plugin_id: system.plugin_id, capability_id: system.capability_id },
    },
  );
  return { ...body, etag };
}

export async function putProfileRequestPermissions(
  system: RequestSystemRef,
  profileID: string,
  save: RequestPermissionSettings,
): Promise<ProfileRequestPermissions> {
  const { body, etag } = await withETag(
    "PUT /api/v2/profiles/{id}/request-permissions/{plugin_id}/{capability_id}",
    {
      path: { id: profileID, plugin_id: system.plugin_id, capability_id: system.capability_id },
      headers: { "If-Match": save.etag },
      body: { settings: save.settings },
    },
  );
  return { ...body, etag };
}
