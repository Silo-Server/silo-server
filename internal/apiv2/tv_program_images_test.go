package apiv2

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
)

const testProgramImagePath = Prefix + "/tv/program-images/prog-1/0123456789abcdef0123456789abcdef?exp=1&sig=s"

// A program's image is served by the program image service, never by the
// logo service, with the logo route's answers: the image, 503 with
// Retry-After while it is fetched, and 404 when the build has no service.
func TestProgramImageRouteAsksTheProgramImageService(t *testing.T) {
	images, logos := &fakeChannelLogos{}, &fakeChannelLogos{}
	deps := Dependencies{
		TVProgramImages: func() TVChannelLogoService { return images },
		TVChannelLogos:  func() TVChannelLogoService { return logos },
	}
	rec := do(t, NewHandler(deps), http.MethodGet, testProgramImagePath, "", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/webp" || images.calls != 1 || logos.calls != 0 {
		t.Fatalf("status %d, type %q, image calls %d, logo calls %d", rec.Code, rec.Header().Get("Content-Type"), images.calls, logos.calls)
	}

	images.err = channellogo.ErrNotReady
	rec = do(t, NewHandler(deps), http.MethodGet, testProgramImagePath, "", nil)
	requireProblem(t, rec, TypeDependencyUnavailable)
	if rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "image") {
		t.Errorf("not ready: Retry-After %q, body %s", rec.Header().Get("Retry-After"), rec.Body.String())
	}

	rec = do(t, NewHandler(Dependencies{}), http.MethodGet, testProgramImagePath, "", nil)
	requireProblem(t, rec, TypeNotFound)
	if strings.Contains(rec.Body.String(), "Logo") {
		t.Errorf("a missing program image is answered as a logo: %s", rec.Body.String())
	}
}
