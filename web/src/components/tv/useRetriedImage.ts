import { useEffect, useState } from "react";

import {
  knownBroken,
  markBroken,
  SOURCE_LOGO_RETRIES,
  SOURCE_LOGO_RETRY_MS,
  worthRetrying,
} from "@/lib/tv/channelLogo";

/**
 * An image the server may still be fetching (503) or refuse for its rate limit
 * (429) the first time it is asked for: it is asked for again a few times,
 * waiting longer each time. One it has not got is not, for any box on the page.
 * An image from anywhere else (`fromServer` false) fails once.
 *
 * `identity` is the image's (see `imageIdentity`), "" for none: a URL that was
 * only signed again is the same image, and failed or waits as before.
 */
export function useRetriedImage(identity: string, fromServer: boolean) {
  const [failed, setFailed] = useState("");
  // How many times the image of `identity` was asked for again.
  const [retries, setRetries] = useState({ identity: "", count: 0 });
  const retried = retries.identity === identity ? retries.count : 0;
  const [waiting, setWaiting] = useState("");
  useEffect(() => {
    if (waiting === "" || waiting !== identity) return;
    const timer = window.setTimeout(
      () => {
        setRetries({ identity: waiting, count: retried + 1 });
        setWaiting("");
      },
      SOURCE_LOGO_RETRY_MS * 2 ** retried,
    );
    return () => window.clearTimeout(timer);
  }, [waiting, identity, retried]);
  return {
    /** For the URL and the element's key: another try is another request. */
    retried,
    /** The image is not given up: it can be drawn, or is waited for. */
    usable: identity !== "" && failed !== identity && !(fromServer && knownBroken(identity)),
    /** The next try is waited for: nothing to draw meanwhile. */
    waiting: identity !== "" && waiting === identity,
    /** Takes the URL that failed; answers whether it is tried again. */
    onError(url: string): boolean {
      const again = fromServer && worthRetrying(url);
      if (again && retried < SOURCE_LOGO_RETRIES) {
        setWaiting(identity);
        return true;
      }
      if (fromServer && !again) markBroken(identity);
      setFailed(identity);
      return false;
    },
  };
}
