// Package channellogo gives live channels the logos their sources name,
// fetched by the server and served from its own route, so that a viewer's
// browser never sees or contacts a source's logo address. Those addresses
// are secrets like every other source address: they can carry account
// details, and a request to them tells the provider who is watching. They
// appear in no log line, error or answer.
//
// What a channel shows, in order: the logo an administrator uploaded (the
// signed artwork route, not this package); else the logo its playlist entry
// names; else the icon its guide channel names; else nothing, and clients
// draw the channel's monogram. The playlist's logo comes first because it
// belongs to the entry the channel was made from, while a guide icon comes
// through a match, by guide id or by name, that several channels can share
// (a standard and a high-definition entry of one guide channel). A logo
// whose fetch failed is passed over for the next until its retry horizon.
//
// Logos are warmed: at start, and within a minute of each refresh of a
// source or guide source and each edit of its channels, the server fetches
// in the background the logo each channel a viewer can see would show, in
// about the guide's order, unless it is stored and fresh or failed within
// its horizon (warm.go). Warming goes through the same fetcher and limits
// as viewers, behind them: it takes at most half of each limit and has room
// of its own in the queue, a step of channels at a time, and it stops while
// live channels or the source are turned off, and short of the cache's
// bound. Program images are not warmed: a guide names one for each of
// thousands of programs.
//
// What warming has not fetched yet is fetched when a viewer's client asks.
// A list read signs a URL for each channel (Service.URLs) and touches
// no network. The route serves a cached logo from disk, and on a miss
// queues the fetch and waits a few seconds for it; past that it answers 503
// with Retry-After and the fetch goes on, so a later request finds it.
// Fetches are deduplicated by address, spaced and limited per host, per
// source and in total, and a failure is remembered with a retry horizon, so
// a guide page that opens cold costs the provider at most a few requests
// per second, and a second view costs nothing.
//
// The cache is per API server, on its disk, bounded in bytes with the least
// recently used logos evicted first. It is derived data: it is not backed
// up and is rebuilt by fetching again. Without a shared store each server of
// a deployment fetches, and warms, for itself.
//
// A deployment whose artwork is in object storage keeps images there too
// (Shared, shared.go), as posters are. An image a server fetches is uploaded
// in the background through the image cache, under keys made of its
// address's digest, and recorded in tv_image_objects; list reads then hand
// out the URL the artwork resolver gives it, in the deployment's delivery
// mode, and the route until then. A server whose disk misses reads the
// stored image before the source; failures are shared through
// tv_image_failures; warming, and letting go of what nothing names, run on
// one server under a lease. The disk stays each server's hot tier for the
// route.
package channellogo
