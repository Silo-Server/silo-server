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

Sending an action again with the same `submission_id` gives its first result,
for a day, before anything else is checked. Otherwise:

1. The portal checks that requests are on, that the account and profile may use
   them, that the title is within the profile's rating limit, and that the
   built-in system has no open request for it. It names the title itself; a
   client sends only a TMDB ID.
2. It resolves the person's permissions. An action or a choice whose permission
   they lack is refused or left out of the form. Submitted values are held
   against the form the plugin shows that person.
3. It records the action with a random token and calls the plugin. Only the
   token says who is acting. It ends with the call, and Silo keeps its hash.
4. The plugin commits its records with the token. In one transaction Silo
   counts limits, checks permissions and approval again, and holds the unique
   keys of open requests.
5. The result is kept by the client's `submission_id`. The call runs to its end
   when the client goes away.

A record that uses a permission needing approval starts as pending. Only an
approve action by someone who may approve, on the version they were looking at,
lets it start. The database refuses an unapproved record that is working, done
or removed, whoever writes it.

## Permissions

A plugin declares its permissions in `Describe`: a key, a name and the media
types each one covers. Silo stores who has them and enforces them in every
commit. A plugin can suggest levels and never grants one.

An administrator sets a level (off, needs approval, allowed) and optionally a
limit over a number of days, separately for movies and series. The access
group overrides the server, and the account overrides its group. Settings that
inherit defer to the next one up. A permission nobody set is off.

A household's main profile can narrow the permissions of its own profiles, with
the same authority it needs to block one from requests. That never widens
anything: the stricter level holds, and a profile's limit counts beside the
account's.

To let someone request 1080p only, leave `request.4k` off for them. A record
that uses it is then refused, whichever action or form it came from.

Some keys belong to Silo:

| Key | Who has it |
| --- | --- |
| `request` | Whoever may request: the [request settings and limits](media-requests.md#who-can-request) decide, for a plugin as for the built-in system. Automatic approval means allowed, otherwise each request needs approval. Its limit counts movies and series together. |
| `request.approve` | Always exists, off or allowed. |
| `request.4k` | Exists while the plugin declares it, with Silo's wording. Its settings belong to no plugin, so they stay when another plugin takes over. |

`request.approve` reaches an account's main profile only, or any profile of the
household could approve its own requests. A second adult who shares an account
therefore can't approve; they need an account of their own.

A server administrator, through the main profile, may approve and has every
declared permission, unless a setting on that account says otherwise. Approving
can't be taken from them. No account limit caps an administrator.

An account or profile blocked from requests holds nothing, and neither does
anyone while requests are off. An administrator can still approve in both
cases. A disabled account never can.

Permissions are read again in each commit, so a change also reaches requests
that are waiting. Approving a request fails when its requester has lost a
permission it uses. One that was allowed goes back to pending when a permission
it uses now needs approval.

### When the plugin changes

- A new permission is off. At first setup an administrator can accept the
  plugin's suggestions as server settings, once. Later suggestions are shown
  and never applied.
- A permission or media type the plugin stops declaring can't be used. Its
  settings stay and apply again when it comes back.
- A renamed permission keeps its settings, which go by key.
- Settings name the plugin, never the installation, so they survive an
  uninstall.

## Reads never wait for the plugin

Badges and lists come from the stored records. With the plugin down, everything
stays readable and new requests fail with an answer that says so.

## Several servers

Each server runs its own copy of the plugin. An administrator's settings are
saved once, and every server hands them to its copy when they change. The
plugin says in `Describe` whether it is set up, so a copy is described again
after it has them.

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

Requests the built-in system has open stay with it until they finish, and a
second one for the same title is refused. Clients that know request systems read
that from `built_in_open`, and list the built-in system's requests with
`GET /requests/mine?system=built_in`. Followers and admin queue operations
remain those of the built-in system.

## Not covered

- Moving requests, settings and servers of the built-in system into a plugin.
- Followers, and requests on behalf of someone else.
- Media other than movies and series.
