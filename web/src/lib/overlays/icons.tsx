import type { CSSProperties, ReactElement, SVGProps } from "react";
import {
  Award,
  Building2,
  Calendar,
  Check,
  Clock,
  Download,
  Film,
  Globe,
  Hourglass,
  Languages,
  LayoutTemplate,
  Monitor,
  Ribbon,
  Shield,
  Star,
  Subtitles,
  TriangleAlert,
  Tv,
  Users,
  Volume2,
  type LucideIcon,
} from "lucide-react";

import { WORDMARK_TEXT, type OverlayIconId } from "./types";

// Lucide icons render directly from the icon ID via this map. Anything not
// here is expected to be a brand mark in BRAND_ICONS below.
const LUCIDE_ICONS: Partial<Record<OverlayIconId, LucideIcon>> = {
  star: Star,
  clock: Clock,
  tv: Tv,
  film: Film,
  award: Award,
  ribbon: Ribbon,
  subtitles: Subtitles,
  languages: Languages,
  building: Building2,
  shield: Shield,
  layout: LayoutTemplate,
  monitor: Monitor,
  volume: Volume2,
  calendar: Calendar,
  globe: Globe,
  users: Users,
  download: Download,
  hourglass: Hourglass,
  alert: TriangleAlert,
  check: Check,
};

// The marks' text: format and brand names, the same in every language.
const HDR_MARK = "HDR";
const HDR10_MARK = "HDR10";
const ATMOS_MARK = "ATMOS";
const AV1_MARK = "AV1";

// Inline brand marks. Each is a tiny SVG component that fills currentColor so
// it inherits the badge's text color (the accent color in vibrant mode, white
// otherwise). The visual style is text-as-mark — close enough to evoke the
// brand without using trademarked logo artwork.

function HDRMark(props: SVGProps<SVGSVGElement>) {
  return (
    <svg viewBox="0 0 26 12" fill="currentColor" {...props}>
      <text
        x="13"
        y="9"
        fontSize="10"
        fontWeight="900"
        textAnchor="middle"
        fontFamily="system-ui, sans-serif"
      >
        {HDR_MARK}
      </text>
    </svg>
  );
}

function HDR10Mark(props: SVGProps<SVGSVGElement>) {
  return (
    <svg viewBox="0 0 40 12" fill="currentColor" {...props}>
      <text
        x="20"
        y="9"
        fontSize="10"
        fontWeight="900"
        textAnchor="middle"
        fontFamily="system-ui, sans-serif"
      >
        {HDR10_MARK}
      </text>
    </svg>
  );
}

function DolbyVisionMark(props: SVGProps<SVGSVGElement>) {
  return (
    <svg viewBox="0 0 16 16" fill="currentColor" {...props}>
      <path d="M8 2c3.3 0 6 2.7 6 6s-2.7 6-6 6-6-2.7-6-6 2.7-6 6-6zm0 1.5A4.5 4.5 0 1 0 8 12.5a4.5 4.5 0 0 0 0-9zm0 0v9a4.5 4.5 0 0 0 0-9z" />
    </svg>
  );
}

function AtmosMark(props: SVGProps<SVGSVGElement>) {
  return (
    <svg viewBox="0 0 40 12" fill="currentColor" {...props}>
      <text
        x="20"
        y="9"
        fontSize="9"
        fontWeight="900"
        textAnchor="middle"
        fontFamily="system-ui, sans-serif"
        letterSpacing="0.5"
      >
        {ATMOS_MARK}
      </text>
    </svg>
  );
}

function AV1Mark(props: SVGProps<SVGSVGElement>) {
  return (
    <svg viewBox="0 0 24 12" fill="currentColor" {...props}>
      <text
        x="12"
        y="9"
        fontSize="10"
        fontWeight="900"
        textAnchor="middle"
        fontFamily="system-ui, sans-serif"
      >
        {AV1_MARK}
      </text>
    </svg>
  );
}

type BrandIcon = (props: SVGProps<SVGSVGElement>) => ReactElement;

const BRAND_ICONS: Partial<Record<OverlayIconId, BrandIcon>> = {
  hdr: HDRMark,
  hdr10: HDR10Mark,
  "dolby-vision": DolbyVisionMark,
  atmos: AtmosMark,
  av1: AV1Mark,
};

const BRAND_ASPECT_RATIOS: Partial<Record<OverlayIconId, readonly [number, number]>> = {
  hdr: [26, 12],
  hdr10: [40, 12],
  "dolby-vision": [16, 16],
  atmos: [40, 12],
  av1: [24, 12],
};

interface OverlayIconProps {
  iconId: OverlayIconId;
  size?: number;
  cssSize?: string;
  /** Shrink wide wordmarks (HDR, HDR10, ATMOS, AV1) proportionally inside a narrow top badge slot. */
  fitWordmark?: boolean;
  className?: string;
}

export function OverlayIcon({
  iconId,
  size = 10,
  cssSize,
  fitWordmark = false,
  className,
}: OverlayIconProps) {
  const lucideStyle: CSSProperties | undefined = cssSize
    ? { width: cssSize, height: cssSize }
    : undefined;
  const aspect = BRAND_ASPECT_RATIOS[iconId];
  const isWordmark = iconId in WORDMARK_TEXT;
  const brandStyle: CSSProperties | undefined =
    fitWordmark && isWordmark && aspect
      ? {
          width: cssSize
            ? `min(calc(${cssSize} * ${Number((aspect[0] / aspect[1]).toFixed(6))}), 100%)`
            : "100%",
          maxWidth: "100%",
          height: "auto",
          aspectRatio: `${aspect[0]} / ${aspect[1]}`,
        }
      : cssSize
        ? { width: "auto", height: cssSize }
        : undefined;
  const Lucide = LUCIDE_ICONS[iconId];
  if (Lucide) {
    return <Lucide size={size} style={lucideStyle} className={className} aria-hidden />;
  }
  const Brand = BRAND_ICONS[iconId];
  if (Brand) {
    // Brand marks use viewBox aspect ratios; width auto-scales from height.
    return <Brand height={size} style={brandStyle} className={className} aria-hidden />;
  }
  return null;
}
