import { expect, it } from "vitest";

import { EMPTY_S3, regionFromEndpoint, s3Settings } from "./s3Setup";

it("keeps artwork and private files apart in one bucket", () => {
  const typed = { ...EMPTY_S3, endpoint: "s3.eu-west-1.amazonaws.com/", bucket: " media " };
  // The server refuses two locations that overlap.
  expect(s3Settings(typed)).toMatchObject({
    "s3.public_endpoint": "https://s3.eu-west-1.amazonaws.com",
    "s3.public_region": "eu-west-1",
    "s3.public_bucket": "media",
    "s3.public_key_prefix": "artwork",
    "s3.private_bucket": "media",
    "s3.private_key_prefix": "private",
  });
  expect(s3Settings({ ...typed, folder: "/silo/", privateBucket: "closed" })).toMatchObject({
    "s3.public_key_prefix": "silo/artwork",
    "s3.private_bucket": "closed",
    "s3.private_key_prefix": "silo/private",
  });
});

it.each([
  ["https://s3.us-east-1.amazonaws.com", "us-east-1"],
  ["https://s3-eu-west-1.amazonaws.com", "eu-west-1"],
  ["s3.dualstack.ap-south-1.amazonaws.com", "ap-south-1"],
  ["https://s3.amazonaws.com", ""],
  ["http://s3.my-house.net:9000", ""],
  ["not a host", ""],
])("reads the region of %s as %j", (endpoint, region) => {
  expect(regionFromEndpoint(endpoint)).toBe(region);
});
