//go:build !silo_node

package imagecache

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/procgroup"
)

// libvips keeps the threads it starts for later images, and a process cannot
// raise their priority again. One started for a background encode would slow the
// images of a manual refresh.
func TestBackgroundEncodeLeavesNoLowThread(t *testing.T) {
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="90" height="40"><rect width="90" height="40" fill="#246"/></svg>`)
	webp, err := base64.StdEncoding.DecodeString("UklGRiQAAABXRUJQVlA4TBcAAAAvWcAJAAdQoo7UrP8BICH8f69F9D/1AgA=") // 90×40, one color
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"poster": makeTestJPEG(t), "svg-logo": svg, "webp-logo": webp} {
		t.Run(name, func(t *testing.T) {
			// Each in a process of its own: threads an earlier image left with
			// libvips would be reused, and hide one that starts from the
			// lowered thread.
			const own = "SILO_TEST_OWN_PROCESS"
			if os.Getenv(own) == "" {
				cmd := exec.Command(os.Args[0], "-test.run=^"+strings.ReplaceAll(t.Name(), "/", "$/^")+"$")
				cmd.Env = append(os.Environ(), own+"=1")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				return
			}
			requireNoLowThreadAfterEncoding(t, data)
		})
	}
}

func requireNoLowThreadAfterEncoding(t *testing.T, data []byte) {
	t.Helper()
	prio, err := unix.Getpriority(unix.PRIO_PROCESS, 0)
	low := 20 - prio + 1 // the system call returns 20 minus the nice value
	if err != nil || low > 19 {
		t.Skipf("the test's priority cannot be lowered: nice %d, %v", low-1, err)
	}
	lowered := 0
	procgroup.OnDiscardedThread(func() {
		if _, err = procgroup.LowerThread(low); err != nil {
			return
		}
		lowered = threadsAtNice(t, low)
		_, err = New(nil).EncodeImageBytes(data, metadata.CacheImageRequest{
			ProviderID: testTMDBProviderID, ContentType: testMoviesContentType, ContentID: "1", Background: true,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if lowered != 1 {
		t.Fatalf("found %d threads at nice %d while encoding, want the encoder's", lowered, low)
	}
	// The encoder's own thread ends a moment later. libvips' would stay for
	// 15 seconds.
	deadline := time.Now().Add(5 * time.Second)
	for threadsAtNice(t, low) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("a thread still runs at nice %d", low)
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // polls for the kernel to end a thread
	}
}

func threadsAtNice(t *testing.T, nice int) (n int) {
	t.Helper()
	stats, _ := filepath.Glob("/proc/self/task/*/stat") // fails only on a bad pattern
	for _, stat := range stats {
		data, err := os.ReadFile(stat)
		if err != nil {
			continue // the thread ended
		}
		// The name before the last parenthesis may hold spaces. Nice is the
		// 17th field after it.
		fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
		if got, err := strconv.Atoi(fields[16]); err == nil && got == nice {
			n++
		}
	}
	return n
}
