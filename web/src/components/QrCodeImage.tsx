import QRCode from "react-qr-code";
import { scanCodeLayout } from "@/lib/scanCode";

/**
 * A QR code in its white box: the margin is the quiet zone. Centered; wider
 * than a narrow column, it reaches into the card's padding.
 */
export function QrCodeImage({ text, label }: { text: string; label: string }) {
  const { pixels, margin } = scanCodeLayout(text);
  return (
    <div className="flex justify-center">
      <div className="shrink-0 rounded-md bg-white" style={{ padding: margin }}>
        <QRCode value={text} size={pixels} role="img" aria-label={label} />
      </div>
    </div>
  );
}
