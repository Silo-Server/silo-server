# TV: who has which channels

`internal/tv/liveaccess` decides which TV channels a profile has. It is a pure
package: callers read the database, and it answers from what they read.

`viewer` in `internal/tv/access.go` asks it for every read, with the limits of the
request on top. The admin API and every review use the same code, so what an
administrator is shown is what a viewer gets.

## Rules

1. An **access group** has all channels, only its chosen ones, or none
   (`access_groups.live_access`). A new group starts with every virtual channel
   and no tuner or playlist (`access.GroupStore.Create`). Its libraries still
   decide what plays on a virtual channel. Nothing else decides who watches a
   live source, so an administrator adds those.
2. An **account** follows its group, or has its own setting, which replaces the
   group's (`users.live_access`, null to follow). Nothing adds up. An account
   with neither has no channels. An administrator has all.
3. **Chosen** is any mix of `tv_access_targets`: all virtual channels, a
   source, a playlist group, a collection, a single channel. Every kind but the
   last includes channels added later.
4. A **regular profile** has what its account has.
5. A **limited profile** is a child, has a rating limit, or requires an advisory
   age. It has virtual channels whose rating is within its limit, and the
   collections and single channels an administrator added to it. It never has
   more than its account, nor a channel rated above its limit. A child without a
   limit is held to PG.
6. A channel that reaches a collection through a playlist group **waits** for
   limited profiles until an administrator allows it (`tv_collection_allowed`).
   Everyone else has it at once. One answer counts for every limited profile. A
   channel added by hand never waits. A channel its source moves to another
   group waits again.

Anything unknown denies: a mode or kind of target this server does not know, a
target that no longer exists. A broad target stored on a profile reaches
nothing.

The profile's own row decides whether it is limited. A policy can add a limit to
a request. That limit filters what the profile has, but doesn't make it a
profile an administrator has to add channels to.

Access is separate from what is on. A channel that is switched off stays part of
someone's access. The rating of a program is judged at each read.

## Programs without a rating

Adding a channel to a limited profile also lets it watch programs there that
have no rating or no advisory age. A target marked `strict` doesn't. The
conversion marks what a profile could already watch, so that programs blocked
before stay blocked. A rating on the channel opens them too, because such a
program takes the channel's rating. A review reports all of these on their own
(`ProfileChange.Opened`), because the list of channels can stay the same.

## Reviews

A change is reviewed by comparing two states. `Approve` completes the state after
the change with what the change answers for waiting channels, and `Diff` lists,
for each profile, the channels added, removed, kept through something else and
waiting. Only a change an administrator reviewed is completed by `Approve`. After
a refresh, or a household's own edit of a profile, channels wait.

`tv.Repository.Reviewed` runs the write itself in its transaction, reads who has
which channels before and after it, and lets it commit only when nobody's access
changes or the request carries the token of exactly that result. So a review is
of the write, not of a model of it, and a channel a playlist adds in between
makes it another review. A preview is the same with the transaction always rolled
back. Deleting a source is the exception: it is judged by `withoutSource` before it
runs, because a large playlist takes long to delete.

A store that isn't about TV (an access group's delete, an account's or a profile's
update) calls `internal/access/review`, which does nothing unless the
administrator's request put a guard on the context. Such a transaction takes
`LockLiveAccess` before any other lock. A household's own edit has no guard.

## Live streams

Access says which channels a profile sees, not how many it can play. An account
with a live stream limit of 0 sees its tuner and playlist channels, and a start
is refused with `no_live_streams`.

## Lineups

One base lineup is shared by everyone (`Projector.EnableLineupCache`), with the
index `liveaccess.Index` beside it: bit sets of channels by source, playlist
group and collection. A profile's view is worked out from its setting over that
index, in memory. A tune and a session's check read a single channel with its
collections instead (`internal/tv/live_access.go`), from the writer database.

## Conversion

`Convert` turns allowances into settings. Nobody gets more than they had, apart
from the automatic virtual channels of rule 5.

- With access for everyone, every group has all channels. An account without a
  group gets its own setting of all channels.
- A server without any account, channel, allowance or access mode is being
  installed. Its Default Group starts as any new group does, with the virtual
  channels.
- With restricted access, a group keeps what its allowances reach. An account
  with allowances of its own gets its own setting of the group's and its own,
  which added up before. That can be more targets than an administrator may save
  at once, and none are dropped.
- A limited profile keeps its collections. What else it could watch from tuners
  and playlists goes into a collection made for it, as a strict target. Profiles
  that could watch the same share one, and one of more than 10,000 channels is
  split. Its id is made of what it holds, so that a restore can compare a backup
  from before settings with a server that was upgraded from it.
- A profile that had more than its account, through allowances of its own, loses
  the difference.

Channels that are off count as any other, so converting while a source is off
takes nothing away. The notice lists what each profile lost and gained.
`TestConversionOpensNothing` compares random servers by the rules in force before
and after, and `TestTheUpgradeOpensNothingDB` does the same with the lineups of
real databases on both sides of the migration.

The migration (`internal/database/live_access_migration.go`) runs in one
transaction and holds the tables it reads, so no edit is lost between the two
models. It renames the old tables to `tv_access_allowances_before_settings` and
`tv_profile_collection_grants_before_settings`. Nothing reads them. They are kept
for a downgrade and can be dropped in a later release.

**Several servers.** Upgrade them together. One of the release before, still
running after the migration, finds its tables gone and answers TV requests with
an error until it is upgraded. What it remembers of access lasts up to four
seconds longer for a stream that is playing. Everything that isn't TV goes on.

**Going back.** Silo doesn't support going back to an older release in place
([release versioning](../release-versioning.md)). Restore the backup from before
the upgrade instead. The migration's way down is for development. The version to
keep has to be lower than the migration's own, `20270101043000`. A release that
came out before it can have migrations with a higher version, so keeping that
release's last version leaves this one in place. Older migrations that are
undone with it run again when the server starts.

It puts the old tables and triggers back as they were at the upgrade, and removes
the collections made for limited profiles. What was changed since is lost:
settings, added channels and answers for waiting ones. The access mode was never
removed from the settings, so it decides again, and so do the old rules: a kids
profile has every channel of a playlist group its collection follows, those that
were waiting included.
