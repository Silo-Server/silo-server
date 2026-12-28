import {
  Fragment,
  useCallback,
  useContext,
  useMemo,
  useState,
  type CSSProperties,
  type ReactNode,
} from "react";

import grain from "@/assets/setup/grain.webp";
import lightAccount from "@/assets/setup/light-account.webp";
import lightChoices from "@/assets/setup/light-choices.webp";
import lightMedia from "@/assets/setup/light-media.webp";
import lightTop from "@/assets/setup/light-top.webp";
import "@/styles/setup.css";

import { StageContext, type SetupScene, type SetupStep, type ShowScene } from "./setupScene";
import { fitSlotText, SLOT_LINE_HEIGHT } from "./slotText";

const ignoreScene: ShowScene = () => {};

/** Holds a screen that is mounted but not on show, and keeps it off the stage. */
export function OffStage({ hidden, children }: { hidden: boolean; children: ReactNode }) {
  const show = useContext(StageContext);
  return (
    <StageContext.Provider value={hidden ? ignoreScene : show}>
      <div hidden={hidden}>{children}</div>
    </StageContext.Provider>
  );
}

/** The logo has three bars, so the four steps after the account share two. */
type Bar = Exclude<SetupStep, "playback" | "ai">;
type View = Bar | "ready";

function viewOf(step: SetupScene["step"]): View {
  if (step === "playback") return "media";
  return step === "ai" ? "choices" : step;
}

interface StageState {
  view: View;
  progress: number;
  /** Kept for every view, so words don't blink out while it moves on. */
  words: Partial<Record<View, string[]>>;
}

/**
 * The room every setup screen stands in: Silo's logo as four dark slabs, lit
 * from behind. It outlives the screens, so the view moves between them.
 */
export function SetupStage({ children }: { children: ReactNode }) {
  const [state, setState] = useState<StageState | null>(null);
  const show = useCallback<ShowScene>(({ step, words = [], progress = 0 }) => {
    const view = viewOf(step);
    setState((prev) => ({ view, progress, words: { ...prev?.words, [view]: words } }));
  }, []);
  return (
    <div className="setup">
      {state ? (
        <div
          className="setup-stage"
          data-step={state.view}
          style={{ "--setup-progress": state.progress } as CSSProperties}
          aria-hidden="true"
        >
          <div className="setup-wall">
            <div data-wall="account" />
            <div data-wall="media" />
            <div data-wall="choices" />
            <div data-wall="ready" />
          </div>
          <div className="setup-grain" style={{ backgroundImage: `url("${grain}")` }} />
          <Mark words={state.words} />
        </div>
      ) : null}
      <StageContext.Provider value={show}>{children}</StageContext.Provider>
    </div>
  );
}

const TOP =
  "M0.167,24.131 A24,24 0 0 1 36.167,3.346 L239.822,120.927 A24,24 0 0 1 239.822,162.496 L36.167,280.077 A24,24 0 0 1 0.167,259.292 Z";
// The three bars are one shape, each lower than the last.
const BAR =
  "M0.167,356.350 A27,27 0 0 1 13.667,332.967 L225.667,210.569 A27,27 0 0 1 266.167,233.952 L266.167,323.098 A27,27 0 0 1 252.667,346.481 L40.667,468.879 A27,27 0 0 1 0.167,445.496 Z";
const SLOT =
  "M81.167,349.097 A11,11 0 0 1 86.667,339.571 L168.667,292.228 A11,11 0 0 1 185.167,301.754 L185.167,330.351 A11,11 0 0 1 179.667,339.877 L97.667,387.220 A11,11 0 0 1 81.167,377.694 Z";

const BARS: { step: Bar; y: number; color: string; light: string; lightY: number }[] = [
  { step: "choices", y: 382.8, color: "#ff8431", light: lightChoices, lightY: 370 },
  { step: "media", y: 191.4, color: "#ff3a5f", light: lightMedia, lightY: 180 },
  { step: "account", y: 0, color: "#215cff", light: lightAccount, lightY: -12 },
];

function Mark({ words }: { words: StageState["words"] }) {
  return (
    <svg className="setup-mark" viewBox="0 0 1440 900" preserveAspectRatio="xMidYMid slice">
      <defs>
        <path id="setup-bar" d={`${BAR} ${SLOT}`} />
        <path id="setup-bar-outline" d={BAR} />
        <path id="setup-slot" d={SLOT} />
        <path id="setup-top" d={TOP} />
        <clipPath id="setup-slot-clip">
          <use href="#setup-slot" />
        </clipPath>
        <linearGradient
          id="setup-face"
          gradientUnits="userSpaceOnUse"
          x1="10"
          y1="220"
          x2="250"
          y2="465"
        >
          <stop offset="0" stopColor="#0d0f14" />
          <stop offset="0.52" stopColor="#08090d" />
          <stop offset="1" stopColor="#06070a" />
        </linearGradient>
        <linearGradient
          id="setup-face-top"
          gradientUnits="userSpaceOnUse"
          x1="0"
          y1="10"
          x2="245"
          y2="275"
        >
          <stop offset="0" stopColor="#0e1015" />
          <stop offset="0.55" stopColor="#090a0e" />
          <stop offset="1" stopColor="#06070b" />
        </linearGradient>
        {BARS.map(({ step, color }) => (
          <Fragment key={step}>
            {/* Strongest where the light behind wraps the slab's edge. */}
            <linearGradient
              id={`setup-rim-${step}`}
              gradientUnits="userSpaceOnUse"
              x1="10"
              y1="230"
              x2="255"
              y2="455"
            >
              <stop offset="0" stopColor={color} stopOpacity="0.3" />
              <stop offset="0.5" stopColor={color} stopOpacity="0.2" />
              <stop offset="0.85" stopColor={color} stopOpacity="0.12" />
              <stop offset="1" stopColor={color} stopOpacity="0.02" />
            </linearGradient>
            {/* The lit wall seen through a slot. */}
            <radialGradient id={`setup-slot-light-${step}`} cx="0.62" cy="0.62" r="0.86">
              <stop offset="0" stopColor={color} stopOpacity="0.52" />
              <stop offset="0.46" stopColor={color} stopOpacity="0.29" />
              <stop offset="0.82" stopColor={color} stopOpacity="0.14" />
              <stop offset="1" stopColor={color} stopOpacity="0.06" />
            </radialGradient>
          </Fragment>
        ))}
        {/* The slab's own shadow on that wall. */}
        <linearGradient id="setup-slot-shadow" x1="0.24" y1="0" x2="0.72" y2="1">
          <stop offset="0" stopColor="#020409" stopOpacity="0.88" />
          <stop offset="0.34" stopColor="#020409" stopOpacity="0.38" />
          <stop offset="0.68" stopColor="#020409" stopOpacity="0.04" />
          <stop offset="1" stopColor="#020409" stopOpacity="0.16" />
        </linearGradient>
      </defs>
      <g className="setup-camera">
        {/* Every light before every slab, so none falls on the face of another. */}
        {BARS.map((bar) => (
          <g key={bar.step} className="setup-slab" data-slab={bar.step} data-lit={bar.step}>
            <image
              className="setup-light"
              href={bar.light}
              x="-220"
              y={bar.lightY}
              width="706"
              height="706"
              preserveAspectRatio="none"
            />
          </g>
        ))}
        <g className="setup-slab" data-slab="top" data-lit="account">
          <image
            className="setup-light"
            href={lightTop}
            x="-220"
            y="-220"
            width="706"
            height="726"
            preserveAspectRatio="none"
          />
        </g>
        {BARS.map((bar) => (
          <g key={bar.step} className="setup-slab" data-slab={bar.step} data-lit={bar.step}>
            <g transform={`translate(0 ${bar.y})`}>
              <use href="#setup-slot" fill="#080606" />
              <use
                href="#setup-slot"
                fill={`url(#setup-slot-light-${bar.step})`}
                className="setup-slot-light"
              />
              <use href="#setup-slot" fill="url(#setup-slot-shadow)" />
              <Edge shape="#setup-bar-outline" />
              <use href="#setup-bar" fill="url(#setup-face)" fillRule="evenodd" />
              <Rim shape="#setup-bar" stroke={`url(#setup-rim-${bar.step})`} />
              <SlotWords words={words[bar.step]} />
            </g>
          </g>
        ))}
        <g className="setup-slab" data-slab="top" data-lit="account">
          <Edge shape="#setup-top" />
          <use href="#setup-top" fill="url(#setup-face-top)" />
          <Rim shape="#setup-top" stroke="url(#setup-rim-account)" />
        </g>
      </g>
    </svg>
  );
}

// Both sides of a slab's edge fade over a few pixels, as stacked strokes. A
// sharp edge or a thin line breaks into steps along these slopes on a
// standard-density screen, where the light behind makes them stand out.
const EDGE = [
  { width: 1.6, opacity: 0.28 },
  { width: 0.8, opacity: 0.5 },
];
const RIM = [
  { width: 5, opacity: 0.28 },
  { width: 2.4, opacity: 0.45 },
];

/** The slab's own dark, spilling a little over the light behind it. */
function Edge({ shape }: { shape: string }) {
  return EDGE.map(({ width, opacity }) => (
    <use
      key={width}
      href={shape}
      fill="none"
      stroke="#08090d"
      strokeWidth={width}
      strokeOpacity={opacity}
    />
  ));
}

/** The light that wraps around onto a slab. */
function Rim({ shape, stroke }: { shape: string; stroke: string }) {
  return (
    <g className="setup-rim">
      {RIM.map(({ width, opacity }) => (
        <use
          key={width}
          href={shape}
          fill="none"
          stroke={stroke}
          strokeWidth={width}
          strokeOpacity={opacity}
        />
      ))}
    </g>
  );
}

let measuring: CanvasRenderingContext2D | null | undefined;

/** A text's width at size 1 in the interface font. */
function textWidth(text: string): number {
  measuring ??= document.createElement("canvas").getContext("2d");
  if (!measuring) return text.length * 0.56;
  measuring.font = '600 100px "Plus Jakarta Sans", sans-serif';
  return measuring.measureText(text).width / 100;
}

function SlotWords({ words }: { words: string[] | undefined }) {
  const fitted = useMemo(() => fitSlotText(words ?? [], textWidth), [words]);
  if (!fitted) return null;
  const { lines, size } = fitted;
  const lineHeight = size * SLOT_LINE_HEIGHT;
  return (
    <g className="setup-words" clipPath="url(#setup-slot-clip)">
      <g transform="translate(133.17 339.72) rotate(-30)">
        {/* The right-to-left layout mirrors the logo; its words turn back. */}
        <g className="setup-words-upright">
          {lines.map((line, index) => (
            <text
              key={index}
              textAnchor="middle"
              fontSize={size}
              y={(index - (lines.length - 1) / 2) * lineHeight + size * 0.34}
            >
              {line}
            </text>
          ))}
        </g>
      </g>
    </g>
  );
}
