package tunerfixture

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Logos. A playlist entry names its channel's logo at /logo/<n>.<ext>, and a
// guide channel its icon at /icon/<n>.png, n being the channel the guide id
// was made from. The pictures come in the shapes and tones real ones do:
// wide and dark on a transparent ground, wide and light on one, square and
// opaque, tall; most are PNG, some JPEG and some GIF.
//
// Some entries have no logo of their own (GuideIconOnly), so that the
// guide's icon is what the server can show. And in a fixture of ten channels
// or more, four logos are broken as real providers' are (LogoFault).

// LogoSlowDelay is how long the slow logo takes to answer.
const LogoSlowDelay = 6 * time.Second

// LogoFault is how a channel's playlist logo is broken.
type LogoFault string

const (
	LogoFine     LogoFault = ""
	LogoSlow     LogoFault = "slow"      // answers after LogoSlowDelay
	LogoMissing  LogoFault = "missing"   // 404
	LogoOversize LogoFault = "oversize"  // a body of 3 MiB
	LogoNotImage LogoFault = "not_image" // a page of text
	LogoHuge     LogoFault = "huge"      // a small PNG that declares 6000x6000 pixels
)

// LogoFaultOf is the fault of channel n's playlist logo.
func (s *Server) LogoFaultOf(n int) LogoFault {
	if len(s.channels) < 10 {
		return LogoFine
	}
	switch n {
	case 3:
		return LogoSlow
	case 4:
		return LogoMissing
	case 6:
		return LogoOversize
	case 8:
		return LogoNotImage
	case 9:
		return LogoHuge
	}
	return LogoFine
}

// GuideIconOnly reports that channel n's playlist entry names no logo, so
// that only its guide channel's icon is there to show. Only channels with a
// guide id of their own are chosen.
func GuideIconOnly(n int) bool { return n%6 == 5 && GuideID(n) != "" }

// logoExt is the format of channel n's logo.
func logoExt(n int) string {
	switch {
	case n%11 == 0:
		return "gif"
	case n%5 == 2:
		return "jpg"
	}
	return "png"
}

// LogoPath is the path of channel n's playlist logo.
func LogoPath(n int) string { return "/logo/" + strconv.Itoa(n) + "." + logoExt(n) }

// IconPath is the path of the guide icon of the guide channel made from
// channel n.
func IconPath(n int) string { return "/icon/" + strconv.Itoa(n) + ".png" }

func (s *Server) countLogo() {
	s.mu.Lock()
	s.logoRequests++
	s.mu.Unlock()
}

// serveLogo serves a channel's playlist logo, or its fault.
func (s *Server) serveLogo(w http.ResponseWriter, r *http.Request, file string) {
	s.countLogo()
	number, ext, _ := strings.Cut(file, ".")
	index, err := strconv.Atoi(number)
	if err != nil || index < 1 || index > len(s.channels)+PlaylistRejects || ext != logoExt(index) {
		http.NotFound(w, r)
		return
	}
	switch s.LogoFaultOf(index) {
	case LogoSlow:
		select {
		case <-time.After(LogoSlowDelay):
		case <-r.Context().Done():
			return
		}
	case LogoMissing:
		http.NotFound(w, r)
		return
	case LogoOversize:
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(bytes.Repeat([]byte{0x89}, 3<<20))
		return
	case LogoNotImage:
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("<html><body>Not a logo.</body></html>\n"))
		return
	case LogoHuge:
		w.Header().Set("Content-Type", "image/png")
		_ = png.Encode(w, image.NewGray(image.Rect(0, 0, 6000, 6000)))
		return
	}
	writeLogo(w, drawLogo(index, index%4), ext)
}

// serveIcon serves a guide channel's icon: the channel's art in another
// shape, so it can be told from the playlist's.
func (s *Server) serveIcon(w http.ResponseWriter, r *http.Request, file string) {
	s.countLogo()
	number, ok := strings.CutSuffix(file, ".png")
	index, err := strconv.Atoi(number)
	if !ok || err != nil || index < 1 || index > len(s.channels) {
		http.NotFound(w, r)
		return
	}
	writeLogo(w, drawLogo(index, (index+2)%4), "png")
}

func writeLogo(w http.ResponseWriter, img image.Image, ext string) {
	var buf bytes.Buffer
	var err error
	switch ext {
	case "jpg":
		w.Header().Set("Content-Type", "image/jpeg")
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
	case "gif":
		w.Header().Set("Content-Type", "image/gif")
		err = gif.Encode(&buf, img, nil)
	default:
		w.Header().Set("Content-Type", "image/png")
		err = png.Encode(&buf, img)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(buf.Bytes())
}

// drawLogo draws channel n's art in one of four styles: a word mark of
// bars, dark on a transparent ground; the same, light; a square badge,
// opaque, with a ring; a tall mark on a transparent ground.
func drawLogo(n, style int) image.Image {
	hue := color.RGBA{R: uint8(60 + n*53%160), G: uint8(60 + n*97%160), B: uint8(60 + n*151%160), A: 255}
	dark := color.RGBA{R: 24, G: 24, B: 32, A: 255}
	light := color.RGBA{R: 250, G: 250, B: 250, A: 255}
	switch style {
	case 0, 1:
		ink := dark
		if style == 1 {
			ink = light
		}
		img := image.NewNRGBA(image.Rect(0, 0, 200, 72))
		// The channel's number as bars, with an accent of its color.
		digits := strconv.Itoa(n)
		x := 8
		for _, d := range digits {
			h := 20 + int(d-'0')*4
			fill(img, x, 72-12-h, x+18, 72-12, ink)
			x += 26
		}
		fill(img, x, 14, x+70, 34, hue)
		fill(img, x, 40, x+50, 58, ink)
		return img
	case 2:
		img := image.NewNRGBA(image.Rect(0, 0, 128, 128))
		fill(img, 0, 0, 128, 128, hue)
		for y := range 128 {
			for x := range 128 {
				dx, dy := x-64, y-64
				if d := dx*dx + dy*dy; d < 44*44 && d > 30*30 {
					img.Set(x, y, light)
				}
			}
		}
		return img
	default:
		img := image.NewNRGBA(image.Rect(0, 0, 72, 144))
		fill(img, 16, 8, 56, 60, hue)
		fill(img, 8, 72, 64, 136, dark)
		fill(img, 24, 88, 48, 120, light)
		return img
	}
}

func fill(img *image.NRGBA, x0, y0, x1, y1 int, c color.Color) {
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			img.Set(x, y, c)
		}
	}
}
