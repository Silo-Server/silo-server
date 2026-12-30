function detectPlatform() {
  const ua = navigator.userAgent;
  if (/AppleTV|tvOS/i.test(ua)) return "tvOS";
  if (/Android TV|GoogleTV/i.test(ua)) return "Android TV";
  if (/Tizen/i.test(ua)) return "Tizen";
  if (/Web0S|webOS|WebOS/i.test(ua)) return "webOS";
  if (/Roku/i.test(ua)) return "Roku";
  if (/Xbox/i.test(ua)) return "Xbox";
  if (/PlayStation/i.test(ua)) return "PlayStation";
  if (/iPad/i.test(ua)) return "iPadOS";
  if (/iPhone/i.test(ua)) return "iOS";
  if (/Android/i.test(ua)) return "Android";
  if (/Macintosh|Mac OS X/i.test(ua)) return "macOS";
  if (/Windows/i.test(ua)) return "Windows";
  if (/Linux/i.test(ua)) return "Linux";
  return "Browser";
}

function detectBrowser() {
  const ua = navigator.userAgent;
  if (/Edg\//i.test(ua)) return "Edge";
  if (/Chrome\//i.test(ua) && !/Edg\//i.test(ua)) return "Chrome";
  if (/Firefox\//i.test(ua)) return "Firefox";
  if (/Safari\//i.test(ua) && !/Chrome\//i.test(ua)) return "Safari";
  return "Browser";
}

/** How this browser names itself in a phone sign-in request. */
export function buildDevicePayload() {
  const platform = detectPlatform();
  const browser = detectBrowser();
  const isBigScreen =
    /tv|roku|playstation|xbox|tizen|webos/i.test(platform) ||
    Math.max(window.innerWidth, window.innerHeight) >= 1600;

  return {
    device_name: isBigScreen ? `${platform} TV` : `${browser} on ${platform}`,
    device_platform: platform,
  };
}
