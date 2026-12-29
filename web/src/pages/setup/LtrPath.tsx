import { PathText } from "@/components/PathText";

/** A path inside a sentence, which stays left to right in every language. */
export function LtrPath({ path }: { path: string }) {
  return (
    <span dir="ltr">
      <PathText path={path} />
    </span>
  );
}
