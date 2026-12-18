import { useT } from "@/i18n";

export function useVersionLabel() {
  const t = useT();
  return (version: string) => {
    switch (version) {
      case "both":
        return t("web.requests.versions.both");
      case "standard":
        return t("web.requests.versions.standard");
      case "uhd":
        return t("web.requests.versions.uhd");
      default:
        return version;
    }
  };
}
