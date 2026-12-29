// Package siloffmpeg is the Silo FFmpeg build a macOS transcode node runs: the
// release `silo node install` downloads and verifies, and the folder beside
// the node's binary it unpacks it into, where FFmpeg discovery finds it.
package siloffmpeg

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// MacOSVersion is the Silo FFmpeg release a macOS node installs. Release
// assets are immutable, so the version and MacOSArchiveSHA256 change together.
// The note beside SILO_FFMPEG_VERSION in the Dockerfile applies to it too.
const MacOSVersion = "8.1.3-silo8"

// MacOSArchiveURL is the release's self-contained macOS Apple Silicon tarball:
// one silo-ffmpeg/ folder holding bin/, lib/ and share/licenses/.
const MacOSArchiveURL = "https://github.com/Silo-Server/silo-ffmpeg/releases/download/v" + MacOSVersion +
	"/silo-ffmpeg-" + MacOSVersion + "-macos-arm64.tar.gz"

// MacOSArchiveSHA256 is the tarball's SHA-256, from the release's
// SHA256SUMS.txt.
const MacOSArchiveSHA256 = "845a22540bd0e03b1d8d6678ee69900136bf1209e3f9123b908f1e7436a225da"

// maxArchiveBytes and maxUnpackedBytes bound the download and what it unpacks
// to; the release is a few tens of MB either way.
const (
	maxArchiveBytes  = 512 << 20
	maxUnpackedBytes = 1 << 30
)

// BundledDir is where a node installed in dir keeps Silo FFmpeg. The folder
// is named for the release, so a node upgrade and its rollback each find
// their own copy.
func BundledDir(dir string) string {
	return filepath.Join(dir, "ffmpeg-"+MacOSVersion)
}

// BundledFFmpeg is the ffmpeg binary in BundledDir(dir).
func BundledFFmpeg(dir string) string {
	return filepath.Join(BundledDir(dir), "bin", "ffmpeg")
}

// Fetch downloads the tarball at url, checks it against wantSHA256, and
// unpacks its silo-ffmpeg/ folder into dst, which must not exist yet. On an
// error, dst is removed.
func Fetch(ctx context.Context, client *http.Client, url, wantSHA256, dst string) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".silo-ffmpeg-*.tar.gz")
	if err != nil {
		return err
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()
	if err := download(ctx, client, url, tmp); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, tmp); err != nil {
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != wantSHA256 {
		return fmt.Errorf("the download from %s has SHA-256 %s, not the expected %s", url, got, wantSHA256)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := os.Mkdir(dst, 0o750); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dst)
		}
	}()
	return unpack(tmp, dst)
}

func download(ctx context.Context, client *http.Client, url string, to io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", url, resp.Status)
	}
	n, err := io.Copy(to, io.LimitReader(resp.Body, maxArchiveBytes+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	if n > maxArchiveBytes {
		return fmt.Errorf("download %s: larger than %d bytes", url, maxArchiveBytes)
	}
	return nil
}

// unpack writes the archive's silo-ffmpeg/ entries into dst without that
// leading folder. It takes only folders and regular files, so a link can't
// point a later entry outside dst.
func unpack(r io.Reader, dst string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	var unpacked int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(hdr.Name)
		if name == "silo-ffmpeg" {
			continue
		}
		rel, ok := strings.CutPrefix(name, "silo-ffmpeg/")
		if !ok || !filepath.IsLocal(rel) {
			return fmt.Errorf("archive entry %q is outside silo-ffmpeg/", hdr.Name)
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o750); err != nil {
				return err
			}
		case tar.TypeReg:
			unpacked += hdr.Size
			if unpacked > maxUnpackedBytes {
				return fmt.Errorf("archive unpacks to more than %d bytes", maxUnpackedBytes)
			}
			if err := writeFile(target, tr, hdr.FileInfo().Mode().Perm()&0o755); err != nil {
				return err
			}
		default:
			return fmt.Errorf("archive entry %q is not a file or folder", hdr.Name)
		}
	}
}

func writeFile(target string, src io.Reader, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode) //nolint:gosec // G304: target is checked to stay under dst.
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, src); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
