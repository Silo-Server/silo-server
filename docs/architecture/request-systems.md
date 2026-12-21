# Request systems

A plugin can run media requests: what can be asked for, what each request says,
and how it is carried out. Silo decides who may do what, stores the records the
plugin writes, and draws them in every client. The plugin contract is
`request_system.v1`, described in the SDK's `docs/request-system.md`.

One request system is active on a server. Until an administrator chooses a
plugin, that is the built-in one ([media requests](media-requests.md)), so an
upgrade changes nothing.

## Who decides what

| Silo | The active plugin |
| --- | --- |
| Who is asking: account, profile, groups | What can be asked for, and with which choices |
| Permissions, limits, who needs approval, who may approve | When and where to order |
| Blocked profiles and rating limits | What each request says: phase, label, progress |
| Storing, backing up and listing requests | When a request is done, stuck or over |
| What is in the library | What to tell people, and when |

A plugin can be stricter than Silo and never looser. It is trusted code
([plugin trust](plugin-trust.md)), so these checks guard against mistakes, not
malice.

## Parts

| Package | Does |
| --- | --- |
| `internal/requestsystem` | Records, commits, actions, due work |
| `internal/requestsystem/permissions` | Who holds which permission |
| `internal/requestsystem/portal` | Checks a person before the plugin is called, answers reads, keeps which system is active, hands the plugin its work |
| `internal/requestsystem/library` | Library facts, and noticing what changed |
| `internal/requestsystem/events` | The outbox for what changed |
| `internal/requestsystem/notices` | Notifications a plugin asks for |
| `internal/requestsystem/bridge` | The `/requests` operations while a plugin is active |
| `internal/requestsystem/assembly` | Puts the parts together at startup |

## An action

1. The portal checks that requests are on, that the account and profile may use
   them, and that the title is within the profile's rating limit. It names the
   title itself; a client sends only a TMDB ID.
2. It resolves the person's permissions. An action or a choice whose permission
   they lack is refused or left out of the form. Submitted values are held
   against the form the plugin shows that person.
3. It records the action with a random token and calls the plugin. Only the
   token says who is acting. It ends with the call, and Silo keeps its hash.
4. The plugin commits its records with the token. In one transaction Silo
   counts limits, checks permissions and approval again, and holds the unique
   keys of open requests.
5. The first result is kept for a day by the client's `submission_id`. The call
   runs to its end when the client goes away.

A record that uses a permission needing approval starts as pending. Only an
approve action by someone who may approve, on the version they were looking at,
lets it start. The database refuses an unapproved record that is working, done
or removed, whoever writes it.

## Reads never wait for the plugin

Badges and lists come from the stored records. With the plugin down, everything
stays readable and new requests fail with an answer that says so.

## Outside orders

A plugin orders outside `Act`, when Silo hands a due record back. It saves its
intent first and looks the order up before sending it again, so a crash on
either side neither loses nor repeats it. A due record is claimed by one server
at a time, and a dead server's claim runs out.

## Deletions

Every minute one server compares the requested titles with the library. An
addition is told at once. A title, season or file has to be gone for an hour,
because upgrades delete the old file before the new one arrives. An
unreachable library is not a deletion.

A delivered request whose title is deleted becomes `removed`. It stops blocking
a new request, and nothing is asked for again without a person: a watchlist does
not ask for a title its profile asked for before.

## Uninstall, reinstall and backup

Records name the plugin and capability, never the installation. They survive an
uninstall, a reinstall finds them, and backups carry them. Private plugin data
is encrypted with the server key. Restoring onto another key leaves it
unreadable, and the plugin is told so rather than given an empty record: it
could otherwise order everything again.

## Older clients

Clients that only know the `/requests` operations keep working. While a plugin
is active, the bridge sends their requests to it with the plugin's default
choices, and shows its records in the states they know:

| Record | Older clients see |
| --- | --- |
| Waiting, approval pending | Pending |
| Waiting otherwise | Approved |
| Working or attention | Processing |
| Done | Available once the title is in the library |
| Ended | Declined or canceled |
| Removed | Nothing, and the title can be asked for again |

Requests the built-in system has open stay with it until they finish, and it
refuses a second one for the same title. Followers and admin queue operations
remain those of the built-in system.

## Not covered

- Moving requests, settings and servers of the built-in system into a plugin.
- Followers, and requests on behalf of someone else.
- Media other than movies and series.
