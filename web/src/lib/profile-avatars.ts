import type { components } from "@/api/v2/schema";
import { t } from "@/i18n";

// The original 40 presets are safe on servers that support farm avatars
// but predate catalog discovery.
const groups = {
  animals: [
    "cow",
    "hen",
    "pig",
    "sheep",
    "horse",
    "sheepdog",
    "cat",
    "duck",
    "goat",
    "donkey",
    "rabbit",
    "alpaca",
  ],
  farmers: [
    "bea",
    "otis",
    "june",
    "kit",
    "dev",
    "rosa",
    "max",
    "malik",
    "hana",
    "samir",
    "lou",
    "amina",
    "tala",
    "luis",
    "mei",
    "arun",
  ],
  harvest: ["corn", "pumpkin", "apple", "carrot"],
  buildings: ["barn", "silo", "windmill", "farmhouse"],
  machines: ["tractor", "harvester", "pickup", "loader"],
} as const;

type Category = keyof typeof groups;
type Icon = (typeof groups)[Category][number];

function preset(icon: Icon) {
  const id = `farm-${icon}`;
  return {
    id,
    get label() {
      return t(`profiles.farm.${icon}`);
    },
    url: `/profile-avatars/${id}.png`,
  };
}

export const legacyAvatarCategories = (Object.keys(groups) as Category[]).map((id) => ({
  id,
  get label() {
    return t(`profiles.farm.${id}`);
  },
  presets: groups[id].map(preset),
}));

export function avatarPresetRef(id: string) {
  return `preset:${id}`;
}

const presetID = /^farm-[a-z0-9]+(?:-[a-z0-9]+)*$/;

export function parseProfileAvatarPresetRef(ref: string | undefined | null) {
  const id = ref?.replace(/^preset:/, "");
  return id && presetID.test(id) ? id : "";
}

function hasText(value: unknown): value is string {
  return typeof value === "string" && value.trim().length > 0;
}

// The signed picture. A server without image_url has only the public path, and
// any other address is ignored so a response cannot name another origin.
function pictureURL(preset: components["schemas"]["AvatarPreset"]) {
  const signed = preset.image_url;
  return hasText(signed) && signed.startsWith(`/api/v2/profile-avatars/${preset.id}.`)
    ? signed
    : preset.url;
}

// Keep the fallback atomic. A malformed response must not send the browser
// to a different origin or leave a half-working picker.
export function avatarCategories(catalog: components["schemas"]["AvatarCatalog"]) {
  const categories = catalog?.categories;
  if (!Array.isArray(categories) || !categories.length) return legacyAvatarCategories;
  const categoryIDs = new Set<string>();
  const presetIDs = new Set<string>();
  for (const category of categories) {
    if (
      !hasText(category?.id) ||
      categoryIDs.has(category.id) ||
      !hasText(category.label) ||
      !Array.isArray(category.presets) ||
      !category.presets.length
    )
      return legacyAvatarCategories;
    categoryIDs.add(category.id);
    for (const preset of category.presets) {
      if (
        !hasText(preset?.id) ||
        !presetID.test(preset.id) ||
        presetIDs.has(preset.id) ||
        !hasText(preset.label) ||
        preset.url !== `/profile-avatars/${preset.id}.png`
      )
        return legacyAvatarCategories;
      presetIDs.add(preset.id);
    }
  }
  return categories.map((category) => ({
    ...category,
    presets: category.presets.map((preset) => ({ ...preset, url: pictureURL(preset) })),
  }));
}
