// Package requestsystem stores the requests of a request_system.v1 plugin and
// enforces what the plugin may not decide itself: who a request belongs to,
// which permissions it may use, how many a person may make, and whether
// someone approved it. The plugin decides everything else a request says.
//
// # Lock order
//
// All transactions run at read committed. Creates and retries first take
// transaction advisory locks in title-key order to check for an earlier
// create or retry. These locks last only until a call is registered. The plugin
// runs without them. A record commit takes its locks in this order:
//
//  1. an advisory lock per account, in account order, then the account rows
//     and the profile rows FOR KEY SHARE, in ID order;
//  2. the action row;
//  3. the records, in ID order;
//  4. what a GrantResolver locks, shared;
//  5. one advisory lock per plugin capability, when the set of unique keys in
//     force changes.
//
// The accounts are those of the person acting and of every record written.
// Their advisory locks make counting a limit and taking a slot one step.
// Locking the accounts and profiles before anything that hangs off them lets
// a commit and a deletion wait for each other instead of deadlocking: a
// deletion locks the account or profile row, then its cascade reaches the
// records. Claims skip locked records and never wait for one.
package requestsystem
