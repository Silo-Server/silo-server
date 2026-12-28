package channellogo

// Kind is what a service fetches, stores and serves: channel logos, or the
// images a guide names for its programs. Each service has its own route,
// signing domain, sizes, bounds, cache and budget; the fetching, the
// address rule, the cache and the failure memory are the same code.
type Kind struct {
	// Name says what one is, in log lines: "channel logo".
	Name string
	// Route is the path prefix a URL names: Route + {subject id} + "/" +
	// {digest}, with exp and sig in the query. The subject is the channel
	// of a logo, the program of an image.
	Route string
	// Domain keys the URL signatures and address digests apart from every
	// other kind's.
	Domain string
	// Sizes are the variants stored and served, by their longest edge in
	// device pixels; DefaultSize is what a request that names no w gets.
	Sizes       []int
	DefaultSize int
	// MaxBytes, MaxEdge and MaxPixels bound one image: the body read, and
	// the raster its header declares.
	MaxBytes  int64
	MaxEdge   int
	MaxPixels int64
}

// LogoKind is a channel's logo: small square tiles.
var LogoKind = Kind{Name: "channel logo", Route: Route, Domain: "channel-logo", Sizes: Sizes, DefaultSize: DefaultSize,
	MaxBytes: MaxLogoBytes, MaxEdge: MaxLogoEdge, MaxPixels: MaxLogoPixels}

// ProgramImageRoute is the path prefix program images are served from.
const ProgramImageRoute = "/api/v2/tv/program-images/"

// ProgramImageKind is the image a guide names for a program: a still or a
// poster, drawn as a panel's backdrop up to a wide screen's width. A
// guide's image is a larger picture than a logo, a 4K still among them.
var ProgramImageKind = Kind{Name: "program image", Route: ProgramImageRoute, Domain: "program-image", Sizes: []int{320, 640, 1280},
	DefaultSize: 640, MaxBytes: 8 << 20, MaxEdge: 4096, MaxPixels: 16_000_000}

func (k Kind) orLogo() Kind {
	if k.Route == "" {
		return LogoKind
	}
	return k
}

// sizeFor is the variant a request for w device pixels gets.
func (k Kind) sizeFor(w string) int {
	n := 0
	for _, c := range w {
		if c < '0' || c > '9' || n > 1<<20 {
			return k.DefaultSize
		}
		n = n*10 + int(c-'0')
	}
	if n <= 0 {
		return k.DefaultSize
	}
	for _, edge := range k.Sizes {
		if edge >= n {
			return edge
		}
	}
	return k.Sizes[len(k.Sizes)-1]
}
