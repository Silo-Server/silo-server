// Package epg is the guide part of live TV channels: it reads guide
// documents an operator supplies, maps their channels to the lineup's live
// channels, and publishes their programs into tv_epg_programs, the one
// timeline the guide, On Now and tune already read.
//
// The parts, each an interface of internal/livetv:
//
//   - Parser reads an XMLTV document as a stream under
//     the bounds in internal/livetv/guide.go and never holds it whole.
//   - Store (livetv.GuideStore) keeps guide sources, the channels each
//     listed and the lineup's mappings on PostgreSQL.
//   - Publisher (livetv.GuidePublisher) writes programs and prunes old ones.
//   - Refresher (livetv.GuideRefresher) is one source's refresh end to end.
//   - PruneTask is the task manager task that prunes when the server starts
//     and every livetv.GuidePruneInterval.
//
// The contract is docs/architecture/tv-live-contract.md.
package epg
