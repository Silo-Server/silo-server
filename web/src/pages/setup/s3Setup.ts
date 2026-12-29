import type { AdminSettingsConnectionCheckRequest } from "@/api/types";

import { withScheme } from "./webAddress";

export interface S3Fields {
  endpoint: string;
  bucket: string;
  accessKey: string;
  secretKey: string;
  region: string;
  folder: string;
  pathStyle: boolean;
  /** Empty keeps private files in `bucket`, in a folder of their own. */
  privateBucket: string;
}

export const EMPTY_S3: S3Fields = {
  endpoint: "",
  bucket: "",
  accessKey: "",
  secretKey: "",
  region: "",
  folder: "",
  pathStyle: true,
  privateBucket: "",
};

/** Set by the deployment, any of these takes the choice of storage out of setup. */
export const S3_SETUP_KEYS = [
  "artwork.storage_backend",
  "s3.public_url_auth",
  ...["public", "private"].flatMap((scope) =>
    ["endpoint", "region", "bucket", "key_prefix", "path_style", "access_key", "secret_key"].map(
      (name) => `s3.${scope}_${name}`,
    ),
  ),
];

/**
 * The region an endpoint names, as in s3.eu-west-1.amazonaws.com. A signature
 * made for another region is refused with an error few people can place.
 */
export function regionFromEndpoint(endpoint: string): string {
  let host: string;
  try {
    host = new URL(withScheme(endpoint)).hostname;
  } catch {
    return "";
  }
  // Ends in a number, so a home server at s3.my-house.net names no region.
  const named = /^s3[.-](?:dualstack\.)?([a-z]+(?:-[a-z]+)*-\d+)\./.exec(host);
  return named?.[1] ?? "";
}

/**
 * The settings that move artwork to the bucket. Artwork and private files are
 * two locations to the server, and they may not overlap, so in one bucket each
 * gets a folder.
 */
export function s3Settings(fields: S3Fields): Record<string, string> {
  const endpoint = withScheme(fields.endpoint);
  const bucket = fields.bucket.trim();
  const folder = fields.folder.trim().replace(/^\/+|\/+$/g, "");
  const inFolder = (name: string) => (folder ? `${folder}/${name}` : name);
  const shared = {
    endpoint,
    region: fields.region.trim() || regionFromEndpoint(endpoint),
    path_style: String(fields.pathStyle),
    access_key: fields.accessKey.trim(),
    secret_key: fields.secretKey.trim(),
  };
  const locations = {
    public: { ...shared, bucket, key_prefix: inFolder("artwork") },
    private: {
      ...shared,
      bucket: fields.privateBucket.trim() || bucket,
      key_prefix: inFolder("private"),
    },
  };
  return {
    "artwork.storage_backend": "s3",
    // Links that expire work with a closed bucket and need nothing else set up.
    "s3.public_url_auth": "presigned",
    ...Object.fromEntries(
      Object.entries(locations).flatMap(([scope, location]) =>
        Object.entries(location).map(([name, value]) => [`s3.${scope}_${name}`, value]),
      ),
    ),
  };
}

/** A test of one location with exactly the values that would be saved. */
export function s3Check(
  settings: Record<string, string>,
  scope: "public" | "private",
): AdminSettingsConnectionCheckRequest {
  const values = Object.fromEntries(
    Object.entries(settings).filter(([key]) => key.startsWith(`s3.${scope}_`)),
  );
  return { values, dirty_keys: Object.keys(values) };
}
