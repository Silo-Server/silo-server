package tonemap

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// smokeTogether decodes the one-frame fixture once, then feeds a copy to
// each conversion. The opening PQ check has already proven that the device
// and filter work. Credit the group only if every branch produces a packet.
// A refusal, timeout or incomplete report falls back to individual checks.
func smokeTogether(ctx context.Context, run CommandRunner, bin string, first smokeConversion, remaining []SourceKind, conversion func(SourceKind) smokeConversion) []SourceKind {
	var kinds []SourceKind
	var filters []string
	for _, kind := range remaining {
		c := conversion(kind)
		// SDR on Radeon bypasses Vulkan. Keep its own VAAPI check so the
		// fallback can reuse it, even when a Vulkan conversion fails.
		if c.groupable && c.encoder == first.encoder && slices.Equal(c.input, first.input) {
			kinds = append(kinds, kind)
			filters = append(filters, c.graph)
		}
	}
	if len(kinds) < 2 || ctx.Err() != nil {
		return nil
	}
	args := first.groupArgs(filters)
	output, err := run(ctx, bin, args...)
	if err != nil || ctx.Err() != nil {
		return nil
	}

	// One packet for each output on VAAPI or QSV, or one for each picture sent
	// through the shared encoder. Lines may arrive out of order.
	packets := strings.Fields(string(output))
	for i := range kinds {
		stream, number := 0, i
		if first.separateEncoders() {
			stream, number = i, 0
		}
		if !slices.Contains(packets, fmt.Sprintf("silo:%d:%d", stream, number)) {
			return nil
		}
	}
	return kinds
}

func (c smokeConversion) separateEncoders() bool {
	return c.encoder == hardwareEncoder(BackendVAAPI) || c.encoder == hardwareEncoder(BackendQSV)
}

func (c smokeConversion) groupArgs(filters []string) []string {
	// Vulkan and OpenCL return frames from separate surface pools.
	// Give each pool its own encoder. CUDA and software can feed the
	// pictures to a single encoder, conserving hardware sessions.
	separate := c.separateEncoders()
	args := append(c.input, "-xerror", "-abort_on", "empty_output_stream")
	var graph strings.Builder
	if separate {
		graph.WriteString("[0:v]")
	}
	fmt.Fprintf(&graph, "split=%d", len(filters))
	for i := range filters {
		fmt.Fprintf(&graph, "[in%d]", i)
	}
	for i, filter := range filters {
		fmt.Fprintf(&graph, ";[in%d]%s[out%d]", i, filter, i)
	}
	if separate {
		args = append(args, "-filter_complex", graph.String())
		for i := range filters {
			args = append(args, "-map", fmt.Sprintf("[out%d]", i))
		}
	} else {
		graph.WriteString(";")
		for i := range filters {
			fmt.Fprintf(&graph, "[out%d]", i)
		}
		fmt.Fprintf(&graph, "concat=n=%d,setpts=N/(25*TB)", len(filters))
		args = append(args, "-vf", graph.String())
	}
	return append(args, "-fps_mode", "passthrough", "-stats_mux_pre", "pipe:1", "-stats_mux_pre_fmt", "silo:{sidx}:{n}", "-c:v", c.encoder, "-f", "null", "-")
}
