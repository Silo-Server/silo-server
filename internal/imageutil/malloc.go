//go:build !silo_node

package imageutil

// libvips and the codecs under it allocate their pixel buffers with malloc on
// whichever OS thread runs the operation, and Silo runs operations from a
// worker pool sized per core. glibc gives every thread that allocates an
// arena of its own, up to eight per core, and keeps most of what is freed in
// an arena for that arena's next allocation. After the artwork of a library
// of about a thousand files was cached on a 16-thread host, about 90 arenas
// held 4.4 GB the process never used again, against a Go heap of about
// 200 MB. With two arenas and the idle release below, the same work peaked at
// 1.9 GB instead of 5 GB and settled at 0.4 GB, in the same time.
//
// Two arenas still kept the decoded rasters a batch freed. glibc serves an
// allocation of at least its mmap threshold with a mapping of its own, which
// free returns to the operating system at once, but it raises the threshold
// to the size of every such block freed, up to 32 MB, so after the first few
// images every raster comes from an arena and stays there. Fixing the
// threshold at SILO_MMAP_THRESHOLD keeps rasters and libwebp's planes in
// mappings of their own. Caching artwork from 32 workers, a 4 MiB threshold
// cut the memory held right after the batch from 1.3 GB to 0.3 GB and lowered
// the peak, for about 3% more CPU. The threshold is now 256 KiB: most resized
// rungs (a w500 to w1280 rendition) and the YUV planes libwebp builds for a
// 1080p still are between the two, and at 4 MiB they still landed in the
// arenas.
//
// The limits are set from a C constructor because glibc fixes the arena
// limit the first time more than eight arenas exist, and by the time a Go
// package init runs the runtime's own threads have taken that many. An
// operator's MALLOC_ARENA_MAX or MALLOC_MMAP_THRESHOLD_, or the matching
// glibc.malloc tunable, wins when it has a value; glibc ignores an empty one,
// so the limit still applies. Other C libraries (musl, macOS) are left alone.

/*
#include <stdlib.h>
#include <string.h>
#if defined(__GLIBC__)
#include <malloc.h>

// The mmap threshold, 256 KiB: an 87-kilopixel RGB raster and up.
#define SILO_MMAP_THRESHOLD (256 << 10)

static int silo_operator_sets(const char *env_name, const char *key) {
	const char *env = getenv(env_name);
	if (env != NULL && env[0] != '\0') {
		return 1;
	}
	const char *tunables = getenv("GLIBC_TUNABLES");
	size_t key_len = strlen(key);
	for (const char *p = tunables; p != NULL && (p = strstr(p, key)) != NULL; p++) {
		const char *value = p + key_len;
		if ((p == tunables || p[-1] == ':') && value[0] != '\0' && value[0] != ':') {
			return 1;
		}
	}
	return 0;
}

__attribute__((constructor)) static void silo_limit_malloc_arenas(void) {
	if (!silo_operator_sets("MALLOC_ARENA_MAX", "glibc.malloc.arena_max=")) {
		mallopt(M_ARENA_MAX, 2);
	}
	if (!silo_operator_sets("MALLOC_MMAP_THRESHOLD_", "glibc.malloc.mmap_threshold=")) {
		mallopt(M_MMAP_THRESHOLD, SILO_MMAP_THRESHOLD);
	}
}

static void silo_malloc_trim(void) { malloc_trim(0); }
#else
static void silo_malloc_trim(void) {}
#endif
*/
import "C"

// releaseFreeMemory returns the pages malloc holds free to the operating
// system. Without it the arenas keep the memory a burst of image work freed;
// see decodeBudget.
func releaseFreeMemory() {
	C.silo_malloc_trim()
}

// TrimNativeMemory returns the pages the C allocator holds free to the
// operating system, as the decode budget does once it has been idle for a
// while. A caller that processes artwork in batches calls it between batches,
// where the budget may never go idle. It does nothing outside glibc.
func TrimNativeMemory() {
	releaseFreeMemory()
}
