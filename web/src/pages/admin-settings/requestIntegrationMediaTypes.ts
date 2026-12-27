import type { RequestIntegration, RequestIntegrationOptions } from "@/api/types";
import { serverKind } from "./requestServerModel";

/** An empty list means all types. Undefined asks the admin to choose for an older plugin. */
export function supportedMediaTypesForConfig(
  pluginConfig: Record<string, unknown>,
  source: RequestIntegration | null,
  options: RequestIntegrationOptions = {},
): string[] | undefined {
  const kind = serverKind({ plugin_config: pluginConfig });
  const detected = options.service_kind?.[0]?.value;
  if (options.supported_media_types?.length && (!detected || detected === kind)) {
    return options.supported_media_types.map((option) => option.value);
  }
  if (source?.supported_media_types?.length && serverKind(source) === kind) {
    return source.supported_media_types;
  }
  return kind ? undefined : [];
}
