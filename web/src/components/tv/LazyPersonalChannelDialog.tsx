import { Suspense, type ComponentProps } from "react";
import { lazyWithExtraMessages } from "@/i18n";

const Editor = lazyWithExtraMessages(() => import("./PersonalChannelDialog"));

export function LazyPersonalChannelDialog(props: ComponentProps<typeof Editor>) {
  return (
    <Suspense fallback={null}>
      <Editor {...props} />
    </Suspense>
  );
}
