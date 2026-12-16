/** A tracker kind's identity: its plugin and capability. */
export function trackerKindKey(kind: { plugin_id: string; capability_id: string }): string {
  return `${kind.plugin_id}\u0000${kind.capability_id}`;
}
