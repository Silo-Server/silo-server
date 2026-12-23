// Package library tells a request_system.v1 plugin what Silo's library holds.
//
// Facts answers what is there now. Watcher notices when it changes for a
// title someone requested and records an event for the plugin: an addition at
// once, a loss only after Grace. Complete says whether a request is satisfied.
//
// The watcher compares instead of being told. Files come and go through
// scans, deleted libraries, manual matches, merges and restores, and a
// comparison covers them all, including the next one somebody adds.
//
// # What is not a loss
//
// The scanner sets missing_since only on files a complete walk of a reachable
// root did not find (docs/architecture/missing-files.md). It leaves the files
// of an unreachable or suddenly empty root alone, so an offline disk changes
// nothing here. The files of a disabled library stay on record too: they are
// not part of Facts, but the watcher looks for them before it calls a copy
// missed.
package library
