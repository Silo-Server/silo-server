/** One metadata provider in a library's chain for a content level. */
export interface ProviderChainStep {
  plugin_installation_id: number;
  capability_id: string;
  enabled: boolean;
}

/** Whether two chains run the same providers in the same order. */
export function sameProviderChain(
  a: readonly ProviderChainStep[],
  b: readonly ProviderChainStep[],
): boolean {
  return (
    a.length === b.length &&
    a.every((step, index) => {
      const other = b[index]!;
      return (
        step.plugin_installation_id === other.plugin_installation_id &&
        step.capability_id === other.capability_id &&
        step.enabled === other.enabled
      );
    })
  );
}
