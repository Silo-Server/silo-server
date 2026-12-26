import "./wrappedReel.css";

// A film reel with a leader that runs off the edge of the screen.
export function Reel() {
  return (
    <svg className="wr-reel" aria-hidden="true" viewBox="0 0 600 600" fill="none">
      <path d="M300 560 Q440 560 520 395 T910 250" stroke="var(--hot)" strokeWidth="53" />
      <path
        d="M300 560 Q440 560 520 395 T910 250"
        stroke="var(--paper)"
        strokeDasharray="11 12"
        strokeWidth="10"
      />
      <g className="wr-spool">
        <circle cx="300" cy="300" r="275" fill="var(--hot)" />
        <circle
          cx="300"
          cy="300"
          r="257"
          stroke="var(--paper)"
          strokeWidth="13"
          strokeDasharray="3 7"
        />
        <circle cx="300" cy="300" r="235" fill="var(--ink)" />
        {Array.from({ length: 6 }, (_, i) => (
          <g key={i} transform={`rotate(${60 * i} 300 300)`}>
            <circle cx="300" cy="148" r="65" fill="var(--paper)" />
            <circle cx="300" cy="148" r="53" stroke="var(--hot)" strokeWidth="4" />
            <circle cx="300" cy="148" r="40" fill="var(--hot)" />
          </g>
        ))}
        <circle cx="300" cy="300" r="58" fill="var(--paper)" />
        <path d="M285 269 333 300 285 331Z" fill="var(--ink)" />
      </g>
    </svg>
  );
}
