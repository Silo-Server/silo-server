// Package notices tells people about the requests of a request_system.v1
// plugin through Silo's notifications. The plugin says what happened and to
// which record; Silo decides who hears it and on which channels.
//
// The headline of a notice comes from its type, so each client shows it in
// the reader's language, as for the built-in request system. The plugin's own
// text is shown as it was written.
package notices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oklog/ulid/v2"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/library"
)

// DeliveryTypeRequestUpdate is a notice no type of the built-in request system
// covers: one for approvers, or that a request failed. Clients that do not
// know it show their generic notification.
const DeliveryTypeRequestUpdate = "request.update"

const (
	audienceApprovers = "approvers"
	kindSubmitted     = "submitted"
	kindApproved      = "approved"
	kindDeclined      = "declined"
	kindAvailable     = "available"
)

// People is what the permission settings know about who may hear of a request.
type People interface {
	// ResolveGrants leaves out the "request" permission of a blocked account
	// or profile, who is then told nothing.
	requestsystem.GrantResolver
	// Approvers returns every profile that may approve requests of this media
	// type now.
	Approvers(ctx context.Context, owner requestsystem.Owner, mediaType string) ([]requestsystem.Person, error)
}

// Ratings knows the rating of titles the library does not have.
type Ratings interface {
	// WithinRatingLimit reports whether the title is within the person's
	// content-rating limit, false when its rating is not known. rating is the
	// plugin's, for a title Silo cannot look up.
	WithinRatingLimit(ctx context.Context, person requestsystem.Person, title *pluginv1.RequestTitle, rating string) (bool, error)
}

// Notifier answers NotifyRequest.
type Notifier struct {
	pool    *pgxpool.Pool
	system  *notifications.System
	scopes  library.Scopes
	people  People
	ratings Ratings
}

// New creates the notifier. scopes should be the resolver catalog requests
// use.
func New(pool *pgxpool.Pool, system *notifications.System, scopes library.Scopes, people People, ratings Ratings) *Notifier {
	return &Notifier{pool: pool, system: system, scopes: scopes, people: people, ratings: ratings}
}

// record is what a notice says about its request.
type record struct {
	id     string
	person requestsystem.Person
	title  *pluginv1.RequestTitle
	rating string
	reason string
}

// flags are the reason_flags of a notice. They use the names of
// notifications.RequestFlags where they mean the same, without its
// request_id: that names a request of the built-in system, of which a profile
// gets each type once.
type flags struct {
	RecordID  string `json:"record_id"`
	DedupeKey string `json:"dedupe_key"`
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	MediaType string `json:"media_type"`
	TMDBID    int    `json:"tmdb_id,omitempty"`
	Title     string `json:"title,omitempty"`
	Year      int32  `json:"year,omitempty"`
	// Reason is the record's, for a declined request.
	Reason string `json:"reason,omitempty"`
}

// NotifyRequest tells the requester, or everyone who may approve, about a
// record. Each person is told once for each record and dedupe key, however
// often the plugin asks and whatever happened to the first notice since.
//
// Someone who has notifications off, is blocked from requests, or has a rating
// limit the title is over is left out. That a title is available is told only
// to someone who can open it in the library now, unless the library has no
// titles of that type. Leaving someone out is not an
// error and not remembered, so the plugin can ask again after the library
// changed. An error reaches the plugin after everyone else has been told, and
// asking again tells only those it concerns.
func (n *Notifier) NotifyRequest(ctx context.Context, owner requestsystem.Owner, req *pluginv1.NotifyRequestRequest) error {
	if err := contract.ValidateNotification(req); err != nil {
		return err
	}
	about := record{id: req.GetRecordId(), title: &pluginv1.RequestTitle{}}
	err := n.pool.QueryRow(ctx, `
		SELECT user_id, profile_id, media_type, external_ids, name, year, content_rating, reason FROM request_system_records
		WHERE plugin_id = $1 AND capability_id = $2 AND id = $3`, owner.PluginID, owner.CapabilityID, about.id).
		Scan(&about.person.AccountID, &about.person.ProfileID, &about.title.MediaType, &about.title.ExternalIds, &about.title.Name, &about.title.Year, &about.rating, &about.reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return requestsystem.ErrRecordNotFound
	}
	if err != nil {
		return fmt.Errorf("reading the record of a notice: %w", err)
	}

	recipients := []requestsystem.Person{about.person}
	if req.GetAudience() == audienceApprovers {
		if recipients, err = n.people.Approvers(ctx, owner, about.title.GetMediaType()); err != nil {
			return fmt.Errorf("listing who may approve a request: %w", err)
		}
		if req.GetKind() == kindSubmitted {
			// They know: it is theirs.
			recipients = slices.DeleteFunc(slices.Clone(recipients), func(p requestsystem.Person) bool { return p == about.person })
		}
	} else if blocked, err := n.blocked(ctx, owner, about); err != nil || blocked {
		return err
	}
	var errs []error
	for _, person := range recipients {
		if err := n.tell(ctx, person, about, req); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (n *Notifier) blocked(ctx context.Context, owner requestsystem.Owner, about record) (bool, error) {
	var grants map[string]requestsystem.Grant
	err := pgx.BeginTxFunc(ctx, n.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) (err error) {
		grants, err = n.people.ResolveGrants(ctx, tx, owner, about.person, about.title.GetMediaType())
		return err
	})
	if err != nil {
		return false, fmt.Errorf("checking a requester: %w", err)
	}
	_, may := grants[requestsystem.PermissionRequest]
	return !may, nil
}

// tell gives one person the notice, unless they had it or are left out.
func (n *Notifier) tell(ctx context.Context, person requestsystem.Person, about record, req *pluginv1.NotifyRequestRequest) error {
	var told bool
	if err := n.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM request_system_notices WHERE record_id = $1 AND dedupe_key = $2 AND user_id = $3 AND profile_id = $4)`,
		about.id, req.GetDedupeKey(), person.AccountID, person.ProfileID).Scan(&told); err != nil || told {
		return err
	}
	preferences, err := n.system.Preferences.Get(ctx, person.AccountID, person.ProfileID)
	if err != nil || !preferences.Enabled {
		return err
	}
	delivery, err := n.delivery(ctx, person, about, req)
	if err != nil || delivery == nil {
		return err
	}
	sent, err := n.system.DispatchOperational(ctx, *delivery, notifications.OperationalDispatch{
		WebhookFilter:           func(hook notifications.Webhook) bool { return hook.NotifyRequests },
		PluginDestinationFilter: func(destination notifications.PluginDestination) bool { return destination.NotifyRequests },
	})
	if err != nil {
		return fmt.Errorf("delivering a request notice: %w", err)
	}
	if sent == nil {
		// Either the inbox has it already, from a call that ended before it
		// could note so below, or the person's access changed since it was
		// checked and they were left out.
		if err := n.pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM notification_deliveries WHERE user_id = $1 AND profile_id = $2
				AND reason_flags ? 'record_id' AND reason_flags ->> 'record_id' = $3 AND reason_flags ->> 'dedupe_key' = $4)`,
			person.AccountID, person.ProfileID, about.id, req.GetDedupeKey()).Scan(&told); err != nil {
			return fmt.Errorf("looking for a request notice: %w", err)
		}
		if !told {
			return nil
		}
	}
	_, err = n.pool.Exec(ctx, `
		INSERT INTO request_system_notices (record_id, dedupe_key, user_id, profile_id) VALUES ($1, $2, $3, $4)
		ON CONFLICT DO NOTHING`, about.id, req.GetDedupeKey(), person.AccountID, person.ProfileID)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23503" {
		return nil // the record was deleted meanwhile
	}
	if err != nil {
		return fmt.Errorf("noting a request notice: %w", err)
	}
	return nil
}

// delivery is the notice for one person, or nil when they are to be left out.
func (n *Notifier) delivery(ctx context.Context, person requestsystem.Person, about record, req *pluginv1.NotifyRequestRequest) (*notifications.Delivery, error) {
	scope, err := library.ScopeOf(ctx, n.pool, n.scopes, person)
	if err != nil || scope == nil {
		return nil, err
	}
	out := &notifications.Delivery{
		ID: ulid.Make().String(), UserID: person.AccountID, ProfileID: person.ProfileID, Type: DeliveryTypeRequestUpdate,
	}
	if req.GetKind() == kindAvailable && library.Tracked(about.title.GetMediaType()) {
		item, err := library.FindFor(ctx, n.pool, about.title, scope)
		if err != nil || item == "" {
			return nil, err
		}
		out.SeriesID = &item // a movie's too: every channel opens this item
	} else if access.HasCeiling(scope.MaxContentRating) {
		if within, err := n.ratings.WithinRatingLimit(ctx, person, about.title, about.rating); err != nil || !within {
			return nil, err
		}
	}
	said := flags{
		RecordID: about.id, DedupeKey: req.GetDedupeKey(), Kind: req.GetKind(), Message: req.GetText(),
		MediaType: about.title.GetMediaType(), Title: about.title.GetName(), Year: about.title.GetYear(),
	}
	if requestsystem.LooksUp(said.MediaType) {
		said.TMDBID, _ = strconv.Atoi(about.title.GetExternalIds()["tmdb"])
	}
	if req.GetAudience() != audienceApprovers {
		// The types existing clients know speak to the requester.
		switch req.GetKind() {
		case kindApproved:
			out.Type = notifications.DeliveryTypeRequestApproved
		case kindDeclined:
			out.Type, said.Reason = notifications.DeliveryTypeRequestDeclined, about.reason
		case kindAvailable:
			out.Type = notifications.DeliveryTypeRequestFulfilled
		}
	}
	out.ReasonFlags, _ = json.Marshal(said) // strings and numbers cannot fail
	return out, nil
}
