import { useServerText } from "@/i18n";

export function useVersionLabel() {
  const text = useServerText();
  return (version: string) => {
    switch (version) {
      case "both":
        return text("web.requests.versions.both", undefined, "Standard + 4K");
      case "standard":
        return text("web.requests.versions.standard", undefined, "Standard");
      case "uhd":
        return text("web.requests.versions.uhd", undefined, "4K");
      default:
        return version;
    }
  };
}
