/**
 * A stored setting as an object, whether it arrives as typed JSON or as the
 * JSON string the admin screens edit. Anything else reads as an empty object.
 */
export function storedObject(value: unknown): Record<string, unknown> {
  try {
    const stored: unknown = typeof value === "string" ? JSON.parse(value) : value;
    return stored && typeof stored === "object" && !Array.isArray(stored)
      ? (stored as Record<string, unknown>)
      : {};
  } catch {
    return {};
  }
}
