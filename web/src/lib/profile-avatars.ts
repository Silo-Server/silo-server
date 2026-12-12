import { t } from "@/i18n";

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
    previewUrl: `/profile-avatars/${id}.png`,
  };
}

export const avatarCategories = (Object.keys(groups) as Category[]).map((id) => ({
  id,
  get label() {
    return t(`profiles.farm.${id}`);
  },
  presets: groups[id].map(preset),
}));

export function avatarPresetRef(id: string) {
  return `preset:${id}`;
}

export function parseProfileAvatarPresetRef(ref: string | undefined | null) {
  const id = ref?.replace(/^preset:/, "");
  return id && avatarCategories.some((group) => group.presets.some((p) => p.id === id)) ? id : "";
}
