import { useId } from "react";
import "./wrappedReel.css";

// Keep the reel separate from the fixed Silo mark. Only the spool turns.
export function Reel() {
  const id = useId();
  const rim = `url(#${id}-rim)`;
  const face = `url(#${id}-face)`;
  return (
    <svg className="wr-reel" aria-hidden="true" viewBox="0 0 600 600" fill="none">
      <defs>
        <linearGradient id={`${id}-rim`} x2="100%" y2="65%">
          <stop stopColor="var(--wr-blue-text)" />
          <stop offset=".38" stopColor="var(--wr-blue)" />
          <stop offset=".72" stopColor="var(--wr-red)" />
          <stop offset="1" stopColor="var(--wr-orange)" />
        </linearGradient>
        <linearGradient id={`${id}-face`} x1="0" y1="0" x2="85%" y2="95%">
          <stop stopColor="var(--wr-blue-text)" />
          <stop offset=".42" stopColor="var(--wr-navy)" />
          <stop offset=".68" stopColor="var(--wr-night)" />
          <stop offset="1" stopColor="var(--wr-red)" stopOpacity=".5" />
        </linearGradient>
      </defs>
      <path d="M300 560 Q440 560 520 395 T910 250" stroke={rim} strokeWidth="44" />
      <path
        d="M300 560 Q440 560 520 395 T910 250"
        stroke="var(--wr-night)"
        strokeDasharray="11 12"
        strokeWidth="10"
      />
      <g className="wr-spool">
        <circle cx="300" cy="300" r="275" fill="var(--wr-night)" stroke={rim} strokeWidth="6" />
        <circle cx="300" cy="300" r="257" stroke={rim} strokeWidth="16" strokeDasharray="4 9" />
        <circle cx="300" cy="300" r="235" fill={face} stroke={rim} strokeWidth="4" />
        {Array.from({ length: 6 }, (_, i) => (
          <g key={i} transform={`rotate(${60 * i} 300 300)`}>
            <circle
              cx="300"
              cy="148"
              r="67"
              stroke="var(--foreground)"
              strokeOpacity=".25"
              strokeWidth="2"
            />
            <circle cx="300" cy="148" r="59" fill="var(--wr-night)" stroke={rim} strokeWidth="3" />
          </g>
        ))}
        <circle cx="300" cy="300" r="60" fill="var(--wr-night)" stroke={rim} strokeWidth="9" />
        <path d="M285 269 333 300 285 331Z" fill="var(--foreground)" />
      </g>
    </svg>
  );
}
