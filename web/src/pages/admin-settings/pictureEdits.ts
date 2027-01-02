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

/** Drops from `edits` what the saved settings already say, and what the chosen storage does not take. */
export function settlePictureEdits(edits: PictureEdits, saved: AdminTvSettings) {
  if ((edits.program_image_storage ?? saved.program_image_storage) === "bucket") {
    // The folder is not shown then, and the server refuses a bucket with pictures saved ahead.
    delete edits.program_image_dir;
    edits.program_image_saving = "viewed";
  }
  for (const key of [
    "program_image_storage",
    "program_image_dir",
    "program_image_saving",
  ] as const) {
    const edit = key === "program_image_dir" ? edits[key]?.trim() : edits[key];
    if (edit === undefined || saved[key] === undefined || edit === saved[key]) delete edits[key];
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
