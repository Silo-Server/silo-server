// Package ingest is the source boundary of live TV channels: the two
// adapters (a network tuner and a playlist source), the playlist parser,
// transport stream validation, tuner discovery and the Feeder that keeps a
// channel's upstream open and redials it (docs/architecture/tv-live-contract.md).
//
// It is the only code that connects to a source, and it does so through
// livetv.GuardedClient and livetv.OpenImportFile alone. No error it returns
// and nothing it logs carries an address: errors are the contract's
// sentinels, mapped from the HTTP client's with livetv.RequestFailure, and
// the failure codes an administrator is shown come from FailureCode.
package ingest
