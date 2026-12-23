package database

import (
	"testing"
)

// recommendPostgresOLTPCases are the hosts TestRecommendPostgresOLTPSettings
// sizes.
var recommendPostgresOLTPCases = []struct {
	name           string
	memoryBudget   int64
	memoryExplicit bool
	cpus           int
	detectedCPUs   int
	want           map[string]string
}{
	{
		name:         "mid-sized host reaches the detected ceilings",
		memoryBudget: 16 * sizeGB,
		cpus:         8,
		want: map[string]string{
			"max_connections":                  "100",
			"shared_buffers":                   "512MB",
			"effective_cache_size":             "12GB",
			"maintenance_work_mem":             "256MB",
			"autovacuum_work_mem":              "64MB",
			"wal_buffers":                      "16MB",
			"min_wal_size":                     "256MB",
			"max_wal_size":                     "2GB",
			"random_page_cost":                 "1.1",
			"effective_io_concurrency":         "1000",
			"work_mem":                         "16MB",
			"huge_pages":                       "off",
			"jit":                              "off",
			"wal_compression":                  "lz4",
			"max_worker_processes":             "8",
			"max_parallel_workers_per_gather":  "4",
			"max_parallel_workers":             "8",
			"max_parallel_maintenance_workers": "4",
		},
	},
	{
		name:         "small host stays under the ceilings",
		memoryBudget: 1 * sizeGB,
		cpus:         4,
		want: map[string]string{
			"shared_buffers":       "256MB",
			"effective_cache_size": "768MB",
			"maintenance_work_mem": "64MB",
			"autovacuum_work_mem":  "64MB",
			"work_mem":             "4MB",
			"wal_buffers":          "7864kB",
			"min_wal_size":         "256MB",
			"max_wal_size":         "2GB",
			"huge_pages":           "off",
		},
	},
	{
		// POSTGRES_TUNE_MEMORY is the way above the detected ceilings.
		name:           "explicit memory budget is not bounded",
		memoryBudget:   32 * sizeGB,
		memoryExplicit: true,
		cpus:           8,
		want: map[string]string{
			"shared_buffers":       "8GB",
			"effective_cache_size": "24GB",
			"maintenance_work_mem": "2GB",
			"autovacuum_work_mem":  "64MB",
			"work_mem":             "77672kB",
			"min_wal_size":         "2GB",
			"max_wal_size":         "8GB",
			"huge_pages":           "try",
		},
	},
}

func TestRecommendPostgresOLTPSettings(t *testing.T) {
	for _, tc := range recommendPostgresOLTPCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := PostgresTuneOptions{
				Enabled:           true,
				Profile:           postgresTuneProfileOLTP,
				MemoryBudgetBytes: tc.memoryBudget,
				MemoryExplicit:    tc.memoryExplicit,
				CPUs:              tc.cpus,
				DetectedCPUs:      tc.detectedCPUs,
				Connections:       100,
				Storage:           postgresTuneStorageNVMe,
				DBSize:            postgresTuneDBSizeMidRAM,
				OSType:            "linux",
			}
			got := make(map[string]string)
			for _, s := range RecommendPostgresOLTPSettings(opts, 18) {
				got[s.Name] = s.Value
			}
			for k, want := range tc.want {
				if got[k] != want {
					t.Errorf("%s = %q, want %q", k, got[k], want)
				}
			}
		})
	}
}
