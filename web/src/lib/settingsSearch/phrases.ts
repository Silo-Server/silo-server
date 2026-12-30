/**
 * Everyday ways to ask for a settings page or a setting, so search answers
 * people who don't know what Silo calls it. Keyed by the page's address, then
 * by the id of the setting's label. Never shown, and English only: search
 * matches them in every interface language.
 *
 * Write what someone would type: a problem ("cpu is at 100 percent"), a wish
 * ("watch offline"), or another product's name for it ("overseerr"). Skip words
 * the label already has.
 */
export type SettingsSearchPhrases = Readonly<
  Record<
    string,
    {
      readonly page?: readonly string[];
      readonly settings?: Readonly<Record<string, readonly string[]>>;
    }
  >
>;

export const SETTINGS_SEARCH_PHRASES: SettingsSearchPhrases = {
  "/admin": {
    page: [
      "is the server ok",
      "what is happening right now",
      "server status",
      "start a scan of everything",
    ],
  },
  "/admin/insights": {
    page: [
      "who is watching right now",
      "what are people watching",
      "most watched movies",
      "how much bandwidth is used",
      "usage statistics",
      "tautulli",
      "is anyone streaming",
      "stop someone's stream",
    ],
    settings: {
      "web.admin.subtitleJobs.title": ["subtitle generation progress", "stuck subtitle job"],
    },
  },
  "/admin/logs": {
    page: [
      "what happened on the server last night",
      "see errors",
      "what went wrong",
      "error messages",
      "troubleshoot a problem",
    ],
  },
  "/admin/diagnostics": {
    page: [
      "app crashed",
      "the app keeps crashing",
      "crash logs from a phone or tv",
      "bug report from an app",
    ],
  },
  "/admin/settings/logging": {
    settings: {
      "web.admin.settings.logging.server.level.label": [
        "write more detail to the log",
        "verbose logs",
        "debug mode",
        "more detailed logs",
      ],
      "web.admin.settings.logging.server.quiet.label": [
        "hide noisy log messages",
        "too much log spam",
      ],
      "web.admin.settings.logging.retention.group": [
        "logs take too much space",
        "how long logs are kept",
      ],
      "web.admin.settings.logging.retention.days.label": [
        "keep logs for fewer days",
        "clear old logs",
      ],
      "web.admin.settings.logging.retention.maxSize.label": [
        "logs filling up the disk",
        "limit log size",
      ],
      "web.admin.settings.logging.retention.permissions.verbosity.label": ["audit log detail"],
    },
  },
  "/admin/libraries": {
    page: [
      "add a movie folder",
      "add a new folder",
      "add tv shows",
      "where are my files",
      "new movies not showing up",
      "missing movies",
      "scan for new files",
      "rescan library",
      "refresh metadata",
      "wrong poster or wrong match",
      "add media",
      "remove a library",
      "music or anime library",
      "real-time monitoring",
      "files not detected",
    ],
  },
  "/admin/collections": {
    page: [
      "group movies together",
      "make a playlist of movies",
      "movie lists",
      "box sets",
      "marvel movies in order",
      "kometa",
    ],
  },
  "/admin/sections": {
    page: [
      "change the home page for everyone",
      "rearrange the front page",
      "what shows on the home screen",
      "recently added row",
      "remove a row from home",
    ],
  },
  "/admin/subtitles": {
    page: ["delete a bad subtitle", "remove downloaded subtitles", "wrong subtitle file"],
  },
  "/admin/settings/library": {
    settings: {
      "web.admin.settings.libraryMetadata.general.allVersions.label": [
        "same movie in two libraries",
        "4k and 1080p versions of a movie",
      ],
      "web.admin.settings.libraryMetadata.scanning.scannerWorkers.label": [
        "scanning is slow",
        "make scans faster",
        "scan uses too much cpu",
      ],
      "web.admin.settings.libraryMetadata.scanning.matcherWorkers.label": [
        "matching is slow",
        "speed up finding metadata",
      ],
      "web.admin.settings.libraryMetadata.scanning.imageWorkers.label": [
        "posters load slowly after a scan",
        "artwork processing speed",
      ],
      "web.admin.settings.libraryMetadata.scanning.personRefresh.label": [
        "actor photos missing",
        "cast information",
      ],
      "web.admin.settings.libraryMetadata.maturity.group": [
        "age restrictions",
        "parental controls",
      ],
      "web.admin.settings.libraryMetadata.maturity.unrated.label": [
        "hide unrated movies from kids",
        "not rated movies",
      ],
      "web.admin.settings.libraryMetadata.ratings.group": [
        "rotten tomatoes score",
        "imdb rating",
        "show review scores",
        "critic scores",
        "metacritic",
        "letterboxd",
      ],
      "web.admin.settings.libraryMetadata.subtitleSync.group": [
        "subtitles out of sync",
        "subtitles are late or early",
      ],
      "web.admin.settings.libraryMetadata.subtitleSync.auto.label": [
        "subtitles don't match the audio",
        "fix subtitle timing",
        "bazarr",
      ],
      "web.admin.settings.libraryMetadata.general.unavailableEpisodes.label": [
        "hide episodes I don't have",
        "missing episodes",
      ],
      "web.admin.settings.libraryMetadata.general.fallbackLanguage.label": [
        "movie titles in the wrong language",
        "titles are in english",
      ],
      "web.admin.settings.libraryMetadata.scanning.realtime.label": [
        "pick up new files right away",
        "new files don't appear until a scan",
      ],
    },
  },
  "/admin/autoscan/activity": {
    page: ["did my new download get picked up", "recent automatic scans"],
  },
  "/admin/autoscan": {
    page: [
      "scan automatically when files are added",
      "sonarr and radarr tell silo about new files",
      "new downloads appear right away",
      "watch a folder for changes",
      "autopulse",
    ],
  },
  "/admin/settings/autoscan": {
    settings: {
      "web.admin.settings.autoscan.polling.interval.label": ["how often to look for new files"],
      "web.admin.settings.autoscan.polling.debounce.label": [
        "one download starts many scans",
        "wait before scanning a changed folder",
      ],
      "web.admin.autoscan.connections.list.title": ["connect sonarr or radarr for scans"],
    },
  },
  "/admin/requests": {
    page: [
      "approve a movie request",
      "someone asked for a movie",
      "pending requests",
      "deny a request",
    ],
  },
  "/admin/requests/discover": {
    page: ["what people can browse to request", "popular movies people can ask for"],
  },
  "/admin/settings/requests": {
    page: [
      "let people ask for movies",
      "overseerr",
      "jellyseerr",
      "ombi",
      "users can request shows",
    ],
    settings: {
      "web.admin.settings.requests.general.allowRequests": ["turn requests on or off"],
      "web.admin.settings.requests.general.approval": [
        "approve requests automatically",
        "auto approve",
        "require my permission for requests",
      ],
      "web.admin.settings.requests.general.requestLimit": [
        "how many movies someone can ask for",
        "too many requests from one person",
      ],
      "web.admin.settings.requests.general.limitWindow": ["requests per week or month"],
      "web.admin.settings.requests.general.watchlist": [
        "watchlist requests",
        "automatically request watchlist",
      ],
      "web.admin.settings.requests.general.forceDual": ["get 4k copies too"],
      "web.admin.settings.requests.servers.label": [
        "connect sonarr",
        "connect radarr",
        "send requests to sonarr and radarr",
      ],
      "web.admin.settings.requests.servers.addServer": ["add sonarr", "add radarr"],
      "web.admin.settings.requests.serverEditor.uhdServer": ["separate radarr for 4k"],
      "web.admin.settings.requests.routing.label": [
        "pick which sonarr gets a request",
        "anime goes to a different server",
        "quality profile and root folder",
      ],
    },
  },
  "/admin/issues": {
    page: ["someone reported a broken movie", "reported problems", "complaints from users"],
  },
  "/admin/settings/issues": {
    settings: {
      "web.admin.issues.settings.general.enabled": [
        "let people report a broken video",
        "report a problem button",
      ],
      "web.admin.issues.trackers.label": ["send reports to github or jira"],
    },
  },
  "/admin/users": {
    page: [
      "make an account for someone",
      "new login for a relative",
      "add a person",
      "add a family member",
      "invite a friend",
      "share my server",
      "delete a user",
      "remove someone's access",
      "reset someone's password",
      "kick someone out",
      "make someone an admin",
      "block a user",
      "give access to one library",
    ],
  },
  "/admin/access-groups": {
    page: [
      "friends share one login",
      "too many tvs playing at once",
      "give several people the same rules",
      "limit what friends can see",
      "limit how many streams someone can use",
      "which libraries people can see",
      "hide a library from someone",
      "simultaneous streams",
      "share only some libraries",
      "limit remote streaming quality",
    ],
  },
  "/admin/devices": {
    page: ["which phones and tvs are connected", "remove an old tv", "see someone's device"],
  },
  "/admin/history-import": {
    page: [
      "move from plex",
      "switch from jellyfin",
      "bring everyone's watch history over",
      "migrate from emby",
    ],
  },
  "/admin/history": {
    page: ["who watched what", "what did someone watch last night", "past plays"],
  },
  "/admin/marker-history": {
    page: [
      "skip intro is in the wrong place",
      "fix the skip intro button",
      "where credits start",
      "wrong intro times",
    ],
  },
  "/admin/nodes": {
    page: [
      "use another computer for transcoding",
      "add a second server",
      "share the load between machines",
      "remote gpu",
    ],
  },
  "/admin/settings/playback": {
    settings: {
      "web.admin.settings.playback.watch.markWatched": [
        "when does a movie count as finished",
        "marked as watched too early",
      ],
      "web.admin.settings.playback.watch.minResume": [
        "something I barely started shows in continue watching",
        "minimum resume time",
      ],
      "web.admin.settings.playback.pausedPlayback.group": ["someone left a movie paused"],
      "web.admin.settings.playback.pausedPlayback.timeout": [
        "stop paused streams",
        "kill idle streams",
      ],
      "web.admin.settings.playback.transcoding.enabled": [
        "turn off transcoding",
        "convert video",
        "only direct play",
        "buffering or stuttering video",
        "server cpu too high",
      ],
      "web.admin.settings.playback.hwAccel.label": [
        "the server fan is loud",
        "video stutters and the server is hot",
        "use my graphics card",
        "gpu transcoding",
        "nvidia nvenc",
        "intel quick sync",
        "qsv",
        "vaapi",
        "amd",
        "cpu is at 100 percent",
        "high cpu usage",
      ],
      "web.admin.settings.playback.transcoding.allowHevc": [
        "h265",
        "x265",
        "better quality at a lower bitrate",
      ],
      "web.admin.settings.playback.transcoding.allow4k": [
        "4k movies buffer",
        "stop converting 4k",
        "uhd",
      ],
      "web.admin.settings.playback.transcoding.dir": [
        "the system drive fills up while people watch",
        "temporary files folder",
        "where temp files go",
        "ram disk",
      ],
      "web.admin.settings.playback.devices.heading": ["choose which graphics card"],
      "web.admin.settings.playback.transcoding.hardwareToneMap": [
        "hdr looks washed out",
        "colors look wrong on a normal tv",
      ],
      "web.admin.settings.playback.transcoding.softwareToneMap": [
        "hdr looks grey",
        "dolby vision looks green or purple",
      ],
      "web.admin.settings.playback.transcoding.throttle": [
        "stop converting so far ahead",
        "save cpu while playing",
      ],
      "web.admin.settings.playback.transcoding.bufferAhead": ["how far ahead to convert"],
      "web.admin.settings.playback.previews.chapterWorkers": ["chapter pictures"],
      "web.admin.settings.playback.previews.interval": [
        "little pictures on the progress bar",
        "thumbnails on the timeline",
        "preview pictures when scrubbing",
        "bif",
        "trickplay",
        "video preview thumbnails",
      ],
      "web.admin.settings.playback.previews.trickplayWorkers": [
        "timeline thumbnails are slow to appear",
      ],
      "web.admin.settings.playback.previews.hdrHeading": ["chapter pictures look washed out"],
      "web.admin.settings.playback.markers.group": [
        "skip intro button",
        "skip credits",
        "skip the opening song",
      ],
      "web.admin.settings.playback.markers.mode": ["where skip intro times come from"],
      "web.admin.settings.playback.markers.detectIntros": [
        "find intros automatically",
        "no skip intro button",
        "intro detection",
      ],
      "web.admin.settings.playback.markers.detectCredits": ["find end credits automatically"],
      "web.admin.settings.markers.tasks.contributeName": ["contribute intro times"],
      "web.admin.settings.playback.transcoding.preset": [
        "better looking transcodes",
        "transcoding quality or speed",
      ],
      "web.admin.settings.playback.transcoding.preferLower": [
        "use the 1080p file instead of converting 4k",
      ],
      "web.admin.settings.playback.speedTests.group": ["test someone's internet speed"],
      "web.admin.settings.playback.newProfileSubtitles.heading": [
        "turn subtitles on for everyone",
        "default subtitles",
      ],
    },
  },
  "/admin/live/channels": {
    page: [
      "make my own tv channel",
      "24/7 channel",
      "dizquetv",
      "tunarr",
      "play shows like a tv station",
    ],
  },
  "/admin/live/sources": {
    page: [
      "watch live tv",
      "connect an antenna",
      "hdhomerun",
      "iptv m3u",
      "tv guide xmltv",
      "cable tv",
      "ota",
    ],
  },
  "/admin/live/collections": {
    page: ["group tv channels", "which channels kids can see"],
  },
  "/admin/settings/live-tv": {
    settings: {
      "web.admin.tv.settings.live": ["turn live tv on or off"],
      "web.admin.tv.access.settings.group": ["who can watch live tv"],
      "web.admin.tv.streamLimits.timeshift": ["pause live tv", "rewind live tv"],
      "web.admin.tv.streamLimits.window": ["how far back live tv can go"],
      "web.admin.tv.tieBreak.heading": ["all tuners are in use"],
    },
  },
  "/admin/downloads": {
    page: ["delete prepared downloads", "free space used by downloads", "see who downloaded what"],
  },
  "/admin/settings/downloads": {
    settings: {
      "web.admin.settings.downloads.enabled.label": [
        "watch offline",
        "save movies to a phone",
        "download for a plane",
        "stop people downloading",
        "sync to a device",
      ],
      "web.admin.settings.downloads.perUser.bandwidth.label": [
        "downloads slow down my internet",
        "limit download speed for one person",
      ],
      "web.admin.settings.downloads.perUser.concurrent.label": [
        "too many downloads at the same time",
      ],
      "web.admin.settings.downloads.perUser.perPeriod.label": [
        "how many movies someone can download",
      ],
      "web.admin.settings.downloads.serverBandwidth.label": [
        "downloads use all my upload speed",
        "total download speed",
      ],
      "web.admin.settings.downloads.transcode.label": [
        "smaller download files",
        "convert downloads for phones",
        "lower quality download",
      ],
      "web.admin.settings.downloads.artifactDir.label": ["where converted downloads are stored"],
      "web.admin.settings.downloads.server.cacheHours.label": ["delete old prepared downloads"],
      "web.admin.settings.downloads.diskCeiling.label": ["stop downloads filling the disk"],
    },
  },
  "/admin/settings/general": {
    settings: {
      "web.admin.settings.general.identity.serverName.label": [
        "rename my server",
        "change the name people see",
      ],
      "web.admin.settings.general.identity.loginSubtitle.label": [
        "message on the login page",
        "welcome text",
      ],
      "web.admin.settings.general.network.publicUrl.label": [
        "use my own domain",
        "web address",
        "links in emails go to the wrong address",
        "custom domain",
      ],
      "web.admin.settings.general.network.lanDiscovery.label": [
        "apps can't find the server",
        "find the server automatically at home",
      ],
      "web.admin.settings.general.network.localUrl.label": ["server ip address", "connect at home"],
      "web.admin.settings.general.network.trustedProxies.label": [
        "nginx",
        "caddy",
        "traefik",
        "cloudflare",
        "everyone has the same ip address",
        "behind a proxy",
      ],
      "web.admin.settings.general.database.maxConnections.label": ["too many database connections"],
      "web.admin.settings.redis.enabled.label": ["cache server"],
    },
  },
  "/admin/settings/appearance": {
    page: ["change how silo looks", "themes", "branding"],
    settings: {
      "web.admin.settings.appearance.logos.wordmark.label": ["use my own logo"],
      "web.admin.settings.appearance.logos.favicon.label": ["browser tab icon"],
      "web.admin.settings.appearance.logos.loginBackground.label": [
        "picture on the login page",
        "sign in wallpaper",
      ],
      "web.admin.settings.appearance.colors.accent.label": [
        "change the colors",
        "theme color",
        "purple to blue",
      ],
      "web.admin.settings.appearance.overlays.enabled.label": ["4k and hdr labels on posters"],
      "settingsManifest.ui.title_art.label": ["movie logo instead of text"],
    },
  },
  "/admin/settings/storage": {
    settings: {
      "web.admin.settings.storage.backend": [
        "use amazon s3",
        "minio",
        "backblaze",
        "cloudflare r2",
        "cloud storage",
        "where posters are saved",
      ],
      "web.admin.settings.storage.localPath": [
        "move artwork to another disk",
        "change where images are stored",
      ],
      "web.admin.settings.storage.cacheImages": [
        "posters fill up the disk",
        "keep posters locally",
      ],
      "web.admin.settings.search.storage.setting.reviewTransition": ["move artwork to s3"],
    },
  },
  "/admin/settings/search": {
    page: ["search can't find a movie", "search is bad", "search is slow"],
    settings: {
      "web.admin.settings.search.provider.label": [
        "better search",
        "typos in search",
        "elasticsearch",
      ],
      "web.admin.settings.search.meili.semantic.label": [
        "find movies by describing them",
        "smart search",
        "ai search",
      ],
    },
  },
  "/admin/settings/network-access": {
    page: [
      "watch away from home",
      "remote access",
      "reach my server from outside",
      "vpn",
      "port forwarding",
      "connect from anywhere",
      "tailscale",
      "zerotier",
      "netbird",
      "cgnat",
      "not reachable from outside",
    ],
    settings: {
      "web.admin.settings.network.direct.enable": ["faster streaming away from home"],
      "web.admin.settings.network.direct.portMapping.label": ["upnp", "open a port on my router"],
    },
  },
  "/admin/tasks": {
    page: [
      "when do scans run",
      "run something every night",
      "schedule a library scan",
      "change the time a job runs",
      "cron",
      "what is running in the background",
      "server is busy at night",
    ],
  },
  "/admin/maintenance": {
    page: [
      "clean up the database",
      "fix a broken database",
      "remove deleted items",
      "empty the trash",
      "clear the cache",
      "restart the server",
    ],
  },
  "/admin/backups": {
    page: [
      "back up my server",
      "don't lose my data",
      "save a copy of my settings",
      "move silo to a new computer",
      "restore after a crash",
      "recover",
    ],
  },
  "/admin/settings/sign-in": {
    settings: {
      "web.admin.settings.signIn.page.allowPasswordLabel": ["turn off passwords"],
      "web.admin.settings.signIn.page.publicSignupsLabel": [
        "let people make their own account",
        "register",
        "create an account themselves",
        "open registration",
        "stop strangers signing up",
      ],
      "web.admin.settings.signIn.page.passwordResetLabel": [
        "forgot password",
        "people forget their password",
      ],
      "web.admin.settings.signIn.page.manageInviteCodes": ["invite people", "invitation link"],
      "web.admin.settings.signIn.page.ssoGroup": [
        "log in with google or microsoft",
        "sso",
        "sign in with google",
        "authentik",
        "authelia",
        "keycloak",
        "ldap",
        "active directory",
        "oauth",
        "openid",
        "oidc",
      ],
      "web.admin.settings.signIn.provider.autoProvision.label": [
        "make accounts automatically from sso",
      ],
      "web.admin.settings.signIn.provider.loginName.title": ["text on the sso button"],
      "web.admin.settings.signIn.network.group": ["log in with tailscale"],
      "web.admin.settings.signIn.page.passwordMinLengthLabel": [
        "stronger passwords",
        "weak passwords",
      ],
      "web.admin.settings.signIn.page.userApiKeysLabel": ["let people make their own api keys"],
    },
  },
  "/admin/settings/security": {
    settings: {
      "web.admin.settings.security.localNetwork.label": [
        "let everyone import from plex or jellyfin at home",
      ],
      "web.admin.settings.security.rateLimit.enable": [
        "stop hackers guessing passwords",
        "brute force",
        "too many requests error",
        "429",
      ],
      "web.admin.settings.security.endpoints.heading": ["login attempts", "failed logins"],
    },
  },
  "/admin/api-keys": {
    page: [
      "let another program use silo",
      "token for a script",
      "home assistant",
      "homepage dashboard widget",
    ],
  },
  "/admin/policy": {
    page: ["custom access rules", "write my own permission rules"],
  },
  "/admin/plugins": {
    page: ["addons", "add-ons", "install an extension", "extra features", "metadata providers"],
  },
  "/admin/settings/providers": {
    settings: {
      "web.admin.settings.search.providers.setting.opensubtitles": [
        "download subtitles automatically",
        "subtitle download account",
        "get subtitles from the internet",
      ],
      "web.admin.settings.providers.subtitlesGroup": ["missing subtitles", "find subtitles online"],
      "web.admin.settings.providers.watchProvidersGroup": [
        "simkl",
        "trakt",
        "sync watched with other services",
      ],
      "web.admin.settings.search.providers.setting.mdblist": ["lists from the internet"],
      "web.admin.settings.search.providers.setting.theintrodb": ["online intro times"],
      "web.admin.settings.markers.provider.priority": ["which skip intro source goes first"],
    },
  },
  "/admin/settings/email": {
    settings: {
      "web.admin.settings.email.enabled": [
        "emails are not arriving",
        "smtp",
        "gmail",
        "turn on email",
      ],
      "web.admin.settings.email.host": ["smtp host"],
      "web.admin.settings.email.fromAddress": ["who emails come from"],
      "web.admin.common.emailTest.send": ["check that email works"],
    },
  },
  "/admin/settings/notifications": {
    page: ["tell people about new episodes", "alerts"],
    settings: {
      "web.admin.settings.notifications.webPush.title": ["browser notifications"],
      "web.admin.settings.search.notifications.setting.applePushApns": ["iphone notifications"],
      "web.admin.settings.search.notifications.setting.androidPushFcm": ["android notifications"],
      "web.admin.settings.notifications.digestHour": [
        "what time the daily email goes out",
        "newsletter",
      ],
      "web.admin.settings.search.notifications.setting.discord": [
        "discord bot",
        "discord messages",
      ],
      "web.admin.settings.notifications.webhooks.title": ["slack", "ntfy", "gotify", "telegram"],
      "web.admin.settings.notifications.serverChannelsCard.title": [
        "post new movies to a discord channel",
        "announce new movies",
      ],
      "web.admin.settings.notifications.serverChannels.addTitle": ["discord webhook"],
    },
  },
  "/admin/settings/ai": {
    page: ["chatgpt", "artificial intelligence", "openai key", "turn off ai"],
    settings: {
      "web.admin.settings.ai.providers.add": [
        "openai",
        "gemini",
        "ollama",
        "claude",
        "use a local ai model",
      ],
      "web.admin.settings.ai.features.translateSubtitles": [
        "subtitles in my language",
        "convert subtitles to spanish",
      ],
      "web.admin.settings.ai.features.createSubtitles": [
        "make subtitles by listening to the movie",
        "make subtitles when there are none",
        "whisper",
        "speech to text",
        "transcribe",
      ],
      "web.admin.settings.ai.features.translateDescriptions": [
        "movie descriptions in another language",
        "plot in my language",
      ],
      "web.admin.settings.ai.tuning.transcriptions": ["limit ai costs", "ai is too expensive"],
    },
  },
  "/admin/recommendations": {
    page: [
      "tune what is recommended to everyone",
      "suggestions are bad",
      "suggested movies",
      "because you watched",
      "improve recommendations",
    ],
  },
  "/admin/settings/compatibility": {
    settings: {
      "web.admin.settings.compatibilityProxies.jellyfin.enable": [
        "use infuse",
        "use swiftfin",
        "use findroid",
        "other apps",
        "kodi",
        "streamyfin",
        "connect a jellyfin client",
      ],
      "web.admin.settings.compatibilityProxies.jellyfin.address": ["jellyfin app can't connect"],
      "web.admin.settings.compatibilityProxies.web.heading": [
        "old browser player",
        "jellyfin website",
      ],
      "web.admin.settings.compatibilityProxies.advanced.sessionTtl": [
        "jellyfin app keeps logging out",
      ],
      "web.admin.settings.compatibilityProxies.audiobookshelf.enable": [
        "audiobook apps",
        "plappa",
        "listen to audiobooks in another app",
      ],
      "web.admin.settings.compatibilityProxies.advanced.addressStreamGrant": [
        "external player asks for a password",
      ],
    },
  },
  "/settings/playback": {
    settings: {
      "settingsManifest.playback.buffering_quality_mode.label": [
        "video keeps buffering",
        "movie keeps pausing to load",
        "picture gets worse by itself",
      ],
      "web.settings.playbackConnection.speed": ["test my internet speed", "is my wifi fast enough"],
      "settingsManifest.player.passout_threshold.label": [
        "are you still watching",
        "keeps playing after I fall asleep",
      ],
      "web.settings.playback.browser.diskBufferLabel": ["load more of the video ahead"],
      "settingsManifest.playback.preferred_quality.label": [
        "video looks blurry",
        "always play in 4k",
        "picture quality is bad",
        "better picture",
        "play original quality",
      ],
      "settingsManifest.playback.max_bitrate_kbps.label": [
        "buffering",
        "video keeps stopping",
        "use less data",
        "slow internet",
        "save mobile data",
      ],
      "settingsManifest.playback.intro_skip_mode.label": [
        "skip the opening song",
        "jump past the theme song",
        "skip intro automatically",
      ],
      "settingsManifest.playback.auto_skip_recap.label": ["skip previously on"],
      "settingsManifest.playback.auto_skip_credits.label": ["skip the end credits"],
      "settings.nextUp.title": ["next episode popup at the end"],
      "settingsManifest.playback.auto_play_next.label": [
        "stop playing the next episode by itself",
        "binge watching",
        "autoplay",
        "keeps playing when I fall asleep",
      ],
      "web.settings.playback.seek.rewindInterval": [
        "go back 10 seconds",
        "how far the back button jumps",
      ],
      "web.settings.playback.seek.forwardInterval": ["skip ahead 30 seconds"],
    },
  },
  "/settings/subtitle-appearance": {
    settings: {
      "web.settings.subtitleAppearance.language.spokenLabel": [
        "watch in the original language",
        "wrong language plays",
        "english audio",
        "dubbed or subbed",
        "foreign audio",
      ],
      "web.settings.metadataLanguage.label": [
        "titles in my language",
        "movie descriptions in another language",
      ],
      "web.settings.subtitleAppearance.subtitles.languageLabel": [
        "subtitles in spanish",
        "which language subtitles use",
      ],
      "web.settings.subtitleAppearance.subtitles.behaviorLabel": [
        "always show subtitles",
        "turn subtitles off",
        "turn captions on",
        "subtitles keep turning on",
      ],
      "settingsManifest.playback.show_forced_subtitles.label": [
        "only translate foreign parts",
        "subtitles for alien languages",
      ],
      "web.settings.subtitleAppearance.text.fontSize": [
        "words at the bottom of the screen are hard to read",
        "subtitles too small",
        "bigger subtitles",
        "make captions larger",
      ],
      "web.settings.subtitleAppearance.text.fontFamily": ["subtitle font"],
      "web.settings.subtitleAppearance.text.fontColor": ["yellow subtitles", "subtitle colour"],
      "web.settings.subtitleAppearance.text.outline": ["subtitles hard to read"],
      "web.settings.subtitleAppearance.background.style": ["black box behind subtitles"],
      "web.settings.subtitleAppearance.background.position": [
        "move subtitles up",
        "subtitles cover the picture",
      ],
      "web.settings.subtitleAppearance.brightness.sdrLabel": ["dim subtitles"],
      "web.settings.subtitleAppearance.brightness.hdrLabel": [
        "subtitles too bright",
        "blinding white subtitles in hdr",
      ],
      "web.settings.subtitleAppearance.timing.offset": [
        "subtitles out of sync",
        "subtitles too early or late",
      ],
    },
  },
  "/settings/devices": {
    page: ["different settings on my tv", "settings for one device only"],
    settings: {
      "web.settings.profileLaunch.label": [
        "stop asking who is watching",
        "skip the profile screen",
      ],
      "web.settings.device.forget": ["remove an old device"],
      "settingsManifest.player.hdr_enabled.label": ["colors look washed out", "turn off hdr"],
      "settingsManifest.player.dolby_vision_enabled.label": ["green or purple picture"],
      "settingsManifest.player.match_frame_rate.label": [
        "choppy motion",
        "judder",
        "screen goes black when a movie starts",
        "24fps",
      ],
      "settingsManifest.player.video_gravity.label": [
        "black bars",
        "zoom to fill the screen",
        "stretch the picture",
      ],
      "settingsManifest.player.orientation_mode.label": ["rotate the video", "landscape"],
      "settingsManifest.player.audio_sync_ms.label": [
        "sound doesn't match lips",
        "audio delay",
        "lip sync",
        "voices out of sync",
      ],
      "settingsManifest.player.playback_speed.label": ["watch faster", "1.5x speed", "slow down"],
      "settingsManifest.player.sleep_timer_default_minutes.label": [
        "stop playing after I fall asleep",
        "turn off at bedtime",
      ],
    },
  },
  "/settings/interface": {
    page: ["change how silo looks", "customize the menu"],
    settings: {
      "web.settings.interface.posterSize": [
        "bigger posters",
        "smaller pictures",
        "more movies on screen",
      ],
      "web.settings.cardOverlay.shortcutsTitle": [
        "buttons on posters",
        "mark watched from the poster",
      ],
      "web.settings.cardOverlay.showBadges": [
        "remove the 4k label from posters",
        "icons on posters",
        "clean posters",
      ],
      "settingsManifest.ui.card_unstarted_episode_counts.label": [
        "number on the show poster",
        "unwatched count",
      ],
      "web.settings.overlays.category.ratings.title": [
        "rotten tomatoes score",
        "score on the poster",
      ],
      "web.settings.interface.menuTitle": [
        "change the sidebar",
        "hide something from the menu",
        "reorder the menu",
      ],
      "web.settings.interface.addLink": ["pin a library to the menu"],
    },
  },
  "/settings/title-pages": {
    settings: {
      "settingsManifest.ui.theme_music_enabled.label": [
        "music plays when I open a show",
        "turn off the music",
      ],
      "settingsManifest.catalog.hide_unwatched_episode_images.label": [
        "hide spoilers",
        "don't spoil episodes",
        "spoiler pictures",
      ],
      "settingsManifest.catalog.hide_unwatched_episode_overviews.label": [
        "hide spoilers",
        "don't spoil the plot",
      ],
      "settingsManifest.ui.title_art.label": ["movie logo instead of text"],
      "settingsManifest.catalog.show_advisory_age.label": [
        "is this ok for my kid",
        "age suggestion",
      ],
    },
  },
  "/settings/accessibility": {
    page: ["i can't see well", "hard to read"],
    settings: {
      "web.settings.accessibility.appLanguage": [
        "change silo to spanish",
        "menus in another language",
      ],
      "web.settings.accessibility.textSize": [
        "bigger letters",
        "text too small",
        "larger font",
        "zoom",
      ],
      "web.settings.accessibility.textWeight": ["bold text"],
      "web.settings.accessibility.contrast": ["grey writing is hard to read", "text is too faint"],
      "web.settings.accessibility.dateFormat": ["day before month", "american dates"],
      "web.settings.accessibility.timeFormat": ["24 hour clock", "am and pm"],
    },
  },
  "/settings/home-screen": {
    page: ["change the front page"],
    settings: {
      "web.settings.nav.setting.homeRows": [
        "rearrange the home page",
        "move rows",
        "remove a row",
        "too much on the home page",
      ],
      "web.home.addRow.addRow": ["add a category to home"],
      "web.home.preferences.hideWatchedLabel": ["don't show movies I've already seen"],
      "web.home.preferences.nextUpLabel": [
        "on deck shows the wrong episode",
        "which episode is suggested next",
      ],
      "web.settings.nav.setting.continueWatching": [
        "remove something from continue watching",
        "shows I started",
      ],
      "web.settings.nav.setting.resetHome": ["put home back to normal"],
    },
  },
  "/settings/libraries": {
    settings: {
      "web.settings.nav.setting.libraryVisibility": [
        "hide a library",
        "don't show anime",
        "can't see a library",
        "remove a library from my menu",
      ],
      "settingsManifest.ui.library_order.label": ["put movies first", "rearrange libraries"],
      "web.settings.library.spokenLanguage": [
        "anime in japanese",
        "different language for one library",
      ],
    },
  },
  "/settings/personalize": {
    page: ["suggestions are bad", "better suggestions", "movies i might like"],
    settings: {
      "web.settings.personalize.refineTitle": ["tell it what I like"],
      "web.settings.notInterestedList.title": [
        "hide a movie from suggestions",
        "bring back something I hid",
        "stop recommending this",
      ],
      "web.settings.personalize.tourTitle": [
        "see the welcome walkthrough again",
        "how do I use silo",
        "show me around",
      ],
    },
  },
  "/settings/requests": {
    page: ["get a movie I bookmarked for later", "ask for a movie automatically"],
  },
  "/settings/connect-apps": {
    page: [
      "log in on my tv",
      "use infuse",
      "use swiftfin",
      "set up another app",
      "other apps",
      "kodi",
      "how do I log in on another app",
    ],
    settings: {
      "web.settings.connectApps.field.server": ["what is the server address"],
      "web.settings.connectApps.troubleshooting.title": [
        "can't log in to an app",
        "login does not work",
      ],
    },
  },
  "/settings/api-keys": {
    page: ["token for a script", "let another program use my account"],
  },
  "/settings/watch-providers": {
    page: ["trakt", "connect simkl", "letterboxd", "imdb list", "anilist"],
    settings: {
      "web.settings.watchProviders.toggle.importWatched.label": ["bring in what I've already seen"],
      "web.settings.watchProviders.toggle.scrobble.label": ["tell simkl what I'm watching"],
      "web.settings.watchProviders.toggle.watchlist.label": ["watchlist from another site"],
      "web.settings.watchProviders.toggle.exportRatings.label": ["share my ratings"],
    },
  },
  "/settings/webhook-sync": {
    page: ["i also use plex", "keep plex and silo in step", "watched in plex shows in silo"],
  },
  "/settings/history-import": {
    page: [
      "move from plex",
      "coming from jellyfin",
      "switch from emby",
      "my watched shows from plex",
      "transfer my history",
    ],
  },
  "/settings/notifications": {
    settings: {
      "web.settings.notifications.episodes.title": [
        "tell me when a new episode is out",
        "new season alert",
        "stop notifications",
      ],
      "web.settings.notifications.push.title": ["pop up on my computer"],
      "web.settings.notifications.email.title": [
        "stop emailing me",
        "too many emails",
        "unsubscribe",
      ],
      "web.settings.notifications.discord.title": ["message me on discord"],
      "web.settings.nav.setting.digest": ["one email a day"],
    },
  },
  "/settings/your-data": {
    settings: {
      "web.settings.yourData.export.title": [
        "save a copy of my history",
        "take my data with me",
        "gdpr",
      ],
      "web.settings.yourData.import.title": ["load my history from a file"],
    },
  },
  "/settings/profiles": {
    page: [
      "add a family member",
      "switch person",
      "separate watch history for my wife",
      "change my picture",
      "avatar",
    ],
    settings: {
      "web.settings.profiles.newProfile": [
        "add someone to my account",
        "make a profile for my child",
      ],
      "web.profiles.pin.label": [
        "lock a profile",
        "password on a profile",
        "stop kids using my profile",
      ],
      "web.profiles.editor.kids": ["child account", "kids mode"],
      "web.profiles.editor.maxContentRating": [
        "stop kids seeing horror movies",
        "block adult movies",
        "no r rated movies",
        "age limit",
        "parental controls",
      ],
      "web.profiles.editor.restrictLibraries": [
        "only show kids movies",
        "hide a library from a child",
      ],
      "web.profiles.streams.heading": ["too many people watching", "who in my family is watching"],
      "web.settings.profiles.deleteTitle": ["remove a profile"],
    },
  },
  "/settings/account": {
    settings: {
      "web.settings.account.password.change": ["new password", "someone knows my password"],
      "web.settings.accountSignIn.title": ["log in with google", "single sign-on"],
    },
  },
  "/settings/sessions": {
    page: ["log out", "someone else is using my account", "hacked"],
    settings: {
      "web.settings.sessions.others.title": ["log out of an old phone", "sign out my tv"],
      "web.settings.sessions.signOutEverywhere": ["log out of all devices"],
    },
  },
};
