package nodemetrics

import (
	"testing"
)

const nvidiaSMIOutput = "0, GPU-1234abcd, 00000000:03:00.0, 71, 63, 12, 812, 8192\n" +
	"1, GPU-5678efgh, 00000000:04:00.0, 5, 0, 0, 100, 8192\n"

func TestParseNVIDIASMI(t *testing.T) {
	gpus := parseNVIDIASMI([]byte(nvidiaSMIOutput))
	if len(gpus) != 2 {
		t.Fatalf("gpus = %+v, want 2", gpus)
	}
	first := gpus[0]
	if first.Index != 0 || first.UUID != "GPU-1234abcd" {
		t.Fatalf("gpus[0] identity = %+v", first)
	}
	// The wide domain nvidia-smi prints has to normalize to the sysfs form or it
	// will never join with a DRM device.
	if first.PCIAddress != "0000:03:00.0" {
		t.Fatalf("PCIAddress = %q, want the normalized sysfs form", first.PCIAddress)
	}
	if *first.GPUUtil != 71 || *first.EncoderUtil != 63 || *first.DecoderUtil != 12 {
		t.Fatalf("gpus[0] utilization = %d/%d/%d", *first.GPUUtil, *first.EncoderUtil, *first.DecoderUtil)
	}
	if *first.MemUsedMB != 812 || *first.MemTotalMB != 8192 {
		t.Fatalf("gpus[0] memory = %d/%d", *first.MemUsedMB, *first.MemTotalMB)
	}
}
