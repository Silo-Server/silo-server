import { describe, expect, it } from "vitest";
import vectors from "../../../docs/design/schemas/buffering-quality/v1/vectors.json";
import { measureProbe, type ProbeMode } from "./probe-meter";

describe("speed test probe vectors", () => {
  for (const vector of vectors.probe_cases)
    it(vector.name, () => {
      const outcome = measureProbe(
        vector.mode as ProbeMode,
        "target_kbps" in vector ? vector.target_kbps : undefined,
        vector.chunks as [number, number][],
        "end" in vector ? vector.end : undefined,
      );
      if (vector.expect === null) {
        expect(outcome.result).toBeNull();
        return;
      }
      const { stop, ...result } = vector.expect;
      expect(outcome).toEqual({ stop, result });
    });
});
