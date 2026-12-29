//go:build !silo_node

package imagecache

import (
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
	// In a process of its own: threads an earlier test left with libvips would
	// be reused, and hide one that starts from the lowered thread.
	const own = "SILO_TEST_OWN_PROCESS"
	if os.Getenv(own) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), own+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	prio, err := unix.Getpriority(unix.PRIO_PROCESS, 0)
	low := 20 - prio + 1 // the system call returns 20 minus the nice value
	if err != nil || low > 19 {
		t.Skipf("the test's priority cannot be lowered: nice %d, %v", low-1, err)
	}
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="90" height="40"><rect width="90" height="40" fill="#246"/></svg>`)
	for name, data := range map[string][]byte{"poster": makeTestJPEG(t), "SVG logo": svg} {
		procgroup.OnDiscardedThread(func() {
			if err = procgroup.LowerThread(low); err != nil {
				return
			}
			_, err = New(nil).EncodeImageBytes(data, metadata.CacheImageRequest{
				ProviderID: testTMDBProviderID, ContentType: testMoviesContentType, ContentID: "1", Background: true,
			})
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// The encoder's own thread ends a moment later. libvips' would stay for
		// 15 seconds.
		deadline := time.Now().Add(5 * time.Second)
		for threadsAtNice(t, low) > 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%s: a thread still runs at nice %d", name, low)
			}
			time.Sleep(5 * time.Millisecond) //nolint:forbidigo // polls for the kernel to end a thread
		}
	}
}

func threadsAtNice(t *testing.T, nice int) (n int) {
	t.Helper()
	stats, err := filepath.Glob("/proc/self/task/*/stat")
	if err != nil {
		t.Fatal(err)
	}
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
