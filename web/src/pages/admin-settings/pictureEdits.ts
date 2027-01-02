import type { AdminTvSettings } from "@/api/v2/adminTv";
import type { AdminTvSettingsPatch } from "@/api/v2/adminTvAccess";

const MIB = 1024 ** 2;
export const MIN_PICTURES_MB = 64;
export const MAX_PICTURES_MB = 1024 ** 2;

/** The staged settings for guide pictures, as their controls hold them. */
export type PictureEdits = Pick<
  AdminTvSettingsPatch,
  "program_image_storage" | "program_image_dir" | "program_image_saving"
> & {
  /** The storage limit as typed, in MB. */
  picturesMB?: string;
};

/** The saved limit in MB, unrounded: one set through the API can be any number of bytes. */
export function savedPicturesMB(settings: AdminTvSettings): string {
  return String((settings.program_image_max_bytes ?? 512 * MIB) / MIB);
}

export function validPicturesMB(text: string): boolean {
  const n = Number(text);
  return Number.isInteger(n) && n >= MIN_PICTURES_MB && n <= MAX_PICTURES_MB;
}

const PICTURE_CHOICES = [
  "program_image_storage",
  "program_image_dir",
  "program_image_saving",
] as const;

export function samePictureSettings(a: AdminTvSettings, b: AdminTvSettings): boolean {
  return [...PICTURE_CHOICES, "program_image_max_bytes" as const].every((key) => a[key] === b[key]);
}

/** Whether `latest` saves to the bucket now, which takes neither a folder nor saving ahead. */
export function bucketDropsEdits(edits: PictureEdits, latest: AdminTvSettings): boolean {
  return (
    (edits.program_image_storage ?? latest.program_image_storage) === "bucket" &&
    (edits.program_image_dir !== undefined || edits.program_image_saving === "ahead")
  );
}

/** Drops from `edits` what the saved settings already say, and what the chosen storage does not take. */
export function settlePictureEdits(edits: PictureEdits, saved: AdminTvSettings) {
  if ((edits.program_image_storage ?? saved.program_image_storage) === "bucket") {
    // The folder is not shown then, and the server refuses a bucket with pictures saved ahead.
    delete edits.program_image_dir;
    edits.program_image_saving = "viewed";
  }
  for (const key of PICTURE_CHOICES) {
    // The folder is compared as typed: a space after the saved one can be the start of a longer name.
    if (edits[key] === undefined || saved[key] === undefined || edits[key] === saved[key])
      delete edits[key];
  }
  const limit = edits.picturesMB;
  if (
    limit === undefined ||
    saved.program_image_max_bytes === undefined ||
    (limit !== "" && Number(limit) === Number(savedPicturesMB(saved)))
  )
    delete edits.picturesMB;
}

/** The part of a settings write that is about guide pictures. */
export function picturesPatch({
  picturesMB,
  program_image_dir: dir,
  ...patch
}: PictureEdits): AdminTvSettingsPatch {
  return {
    ...patch,
    ...(dir === undefined ? {} : { program_image_dir: dir.trim() }),
    ...(picturesMB === undefined ? {} : { program_image_max_bytes: Number(picturesMB) * MIB }),
  };
}
