package handlers

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// maxPartyGuestNameRunes bounds the name a guest gives themselves.
const maxPartyGuestNameRunes = 40

type guestSocketTickets interface {
	Mint(ctx context.Context, p watchtogether.GuestPrincipal) (string, time.Time, error)
	Consume(ctx context.Context, ticket string) (watchtogether.GuestSocketCredential, error)
}

// WatchPartyGuestHandler lets hosts invite people without an account to a
// Watch Party, and serves those guests everything but playback.
type WatchPartyGuestHandler struct {
	Room     *WatchTogetherHandler
	Playback *PartyGuestPlayback
	Tickets  guestSocketTickets
	// Details and Scopes read the party's title with the host's access.
	Details interface {
		GetWatchDetail(ctx context.Context, contentID string, filter catalog.AccessFilter) (*catalog.WatchDetail, error)
	}
	Scopes apimw.ViewerResolver
	// ServerName is the name the invitation shows.
	ServerName    func(ctx context.Context) (string, error)
	checkInterval time.Duration
}

// PartyGuestInviteView is what an invitation shows before it is accepted.
type PartyGuestInviteView struct {
	HostName, ServerName string
	ExpiresAt            time.Time
}

// PartyGuestTitle describes what the party plays, without anything that names
// it in the library.
type PartyGuestTitle struct {
	SelectionRevision                 int64
	Type, Title, SeriesTitle          string
	SeasonNumber, EpisodeNumber, Year int
	DurationSeconds                   float64
	PosterURL, PosterThumbhash        string
	BackdropURL, BackdropThumbhash    string
	AudioTracks                       []PartyGuestAudioTrack
}

type PartyGuestAudioTrack struct {
	Index                  int
	Language, Label, Codec string
	Channels               int
	Default                bool
}

// PartyGuestSessionView is the party as its guest finds it. Title is nil while
// nothing is selected or the host cannot see it.
type PartyGuestSessionView struct {
	Room  watchtogether.GuestSnapshot
	Title *PartyGuestTitle
}

// PartyGuestDisplayName cleans the name a guest gives themselves, and reports
// whether anything usable is left.
func PartyGuestDisplayName(name string) (string, bool) {
	name = singleLineName(name)
	return name, utf8.RuneCountInString(name) <= maxPartyGuestNameRunes && strings.IndexFunc(name, visibleRune) >= 0
}

// CreateWatchPartyGuestInvite makes an invite as the room's host.
func (h *WatchPartyGuestHandler) CreateWatchPartyGuestInvite(ctx context.Context, roomID string, userID int, profileID string, reusable bool) (watchtogether.GuestInvite, error) {
	return h.Room.Service.CreateGuestInvite(ctx, roomID, userID, profileID, reusable)
}

// ListWatchPartyGuests lists the room's usable invites and guests for its host,
// and how many it may have.
func (h *WatchPartyGuestHandler) ListWatchPartyGuests(ctx context.Context, roomID string, userID int, profileID string) ([]watchtogether.GuestView, int, error) {
	return h.Room.Service.ListGuests(ctx, roomID, userID, profileID)
}

// EndWatchPartyGuest revokes an invite or removes a guest as the room's host.
func (h *WatchPartyGuestHandler) EndWatchPartyGuest(ctx context.Context, roomID string, userID int, profileID, guestID string) error {
	if err := h.Room.Service.EndGuestAsHost(ctx, roomID, userID, profileID, guestID); err != nil {
		return err
	}
	h.endStreams(ctx, guestID)
	return nil
}

// endStreams ends the streams of a guest whose seat has ended, so they have
// stopped when the request answers. The sweep ends whatever is left.
func (h *WatchPartyGuestHandler) endStreams(ctx context.Context, guestID string) {
	if h.Playback == nil {
		return
	}
	if err := h.Playback.EndAll(ctx, guestID); err != nil {
		slog.WarnContext(ctx, "watch party guest streams end with the next sweep", "component", "api", "error", err)
	}
}

// LookupWatchPartyGuestInvite shows an invitation without accepting it.
func (h *WatchPartyGuestHandler) LookupWatchPartyGuestInvite(ctx context.Context, token string) (PartyGuestInviteView, error) {
	info, err := h.Room.Service.LookupGuestInvite(ctx, token)
	if err != nil {
		return PartyGuestInviteView{}, err
	}
	view := PartyGuestInviteView{HostName: info.HostName, ExpiresAt: info.ExpiresAt}
	view.ServerName, err = h.ServerName(ctx)
	return view, err
}

// ClaimWatchPartyGuestInvite seats a guest. The caller has validated name.
func (h *WatchPartyGuestHandler) ClaimWatchPartyGuestInvite(ctx context.Context, token, pass, name string) (watchtogether.GuestPrincipal, error) {
	return h.Room.Service.ClaimGuestInvite(ctx, token, pass, name)
}

// WatchPartyGuestSession reads the party and its title for a guest.
func (h *WatchPartyGuestHandler) WatchPartyGuestSession(ctx context.Context, p watchtogether.GuestPrincipal) (PartyGuestSessionView, error) {
	snapshot, err := h.Room.Service.GuestSnapshot(ctx, p)
	if err != nil {
		return PartyGuestSessionView{}, err
	}
	title, err := h.title(ctx, p)
	return PartyGuestSessionView{Room: snapshot, Title: title}, err
}

func (h *WatchPartyGuestHandler) title(ctx context.Context, p watchtogether.GuestPrincipal) (*PartyGuestTitle, error) {
	room, err := h.Room.Service.GetRoom(ctx, p.RoomID)
	if err != nil {
		return nil, err
	}
	if room.SelectedContentID == nil || room.SelectedFileID == nil {
		return nil, nil
	}
	ctx, err = HostScopeForGuest(ctx, h.Scopes, p)
	if err != nil {
		return nil, err
	}
	scope, ok := access.GetScope(ctx)
	if !ok {
		return nil, errors.New("watch party host has no access scope")
	}
	filter := AccessFilterForScope(scope, p.HostUserID, p.ProfileID(), "")
	filter.SelectedFileID, filter.OmitWatchPreparation = *room.SelectedFileID, true
	detail, err := h.Details.GetWatchDetail(ctx, *room.SelectedContentID, filter)
	if isNotFound(err) || catalog.IsWatchTargetNotPlayable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	file := detail.File(*room.SelectedFileID)
	if file == nil {
		return nil, nil
	}
	title := &PartyGuestTitle{SelectionRevision: room.SelectionRevision, Type: detail.Type, Title: detail.Title,
		SeriesTitle: detail.SeriesTitle, SeasonNumber: detail.SeasonNumber, EpisodeNumber: detail.EpisodeNumber, Year: detail.Year,
		DurationSeconds: file.PreciseDuration, PosterURL: detail.PosterURL, PosterThumbhash: detail.PosterThumbhash,
		BackdropURL: detail.BackdropURL, BackdropThumbhash: detail.BackdropThumbhash,
		AudioTracks: make([]PartyGuestAudioTrack, 0, len(file.AudioTracks))}
	if title.DurationSeconds <= 0 {
		title.DurationSeconds = float64(file.Duration)
	}
	for i, track := range file.AudioTracks {
		title.AudioTracks = append(title.AudioTracks, PartyGuestAudioTrack{Index: i, Language: track.Language,
			Label: track.Title, Codec: track.Codec, Channels: track.Channels, Default: track.Default})
	}
	return title, nil
}

// LeaveWatchPartyAsGuest ends the guest's own seat. Leaving again succeeds.
func (h *WatchPartyGuestHandler) LeaveWatchPartyAsGuest(ctx context.Context, p watchtogether.GuestPrincipal) error {
	if err := h.Room.Service.EndGuest(ctx, p.GuestID, watchtogether.GuestEndLeft); err != nil {
		return err
	}
	h.endStreams(ctx, p.GuestID)
	return nil
}

// WatchPartyGuestInvitesAvailable reports whether the account may invite
// guests, and how many per party.
func (h *WatchPartyGuestHandler) WatchPartyGuestInvitesAvailable(ctx context.Context, userID int) (bool, int, error) {
	return h.Room.Service.GuestInvitesAvailable(ctx, userID)
}
