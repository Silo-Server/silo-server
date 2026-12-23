package portal

import (
	"context"
	"fmt"
	"slices"

	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requests/conditions"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/rules"
)

// Rules reads the administrator's rules. *rules.Store implements it.
type Rules interface {
	List(ctx context.Context, owner requestsystem.Owner, mediaType string) ([]rules.Rule, error)
}

// TitleLookup looks up what rules match a movie or series on, or fails with
// requests.ErrTitleUnavailable. *requests.Service implements it.
type TitleLookup interface {
	TitleFacts(ctx context.Context, mediaType mediarequests.MediaType, tmdbID int) (conditions.Facts, error)
}

// subject is what an action is about, as rules judge it.
type subject struct {
	title *pluginv1.RequestTitle
	// requester is the account that asked, whoever acts on the request now.
	requester int
	facts     conditions.Facts
	// complete is set when nothing is left to look up.
	complete bool
}

// statedFacts are what is known of a title without looking it up.
func statedFacts(title *pluginv1.RequestTitle, rating string) conditions.Facts {
	return conditions.Facts{Year: int(title.GetYear()), ContentRating: &rating}
}

// matchingRules returns the rules that apply to the subject. A title is looked
// up only when a rule needs it, and one that cannot be fails the action: left
// out, the rule would send the request to the wrong place.
func (s *Service) matchingRules(ctx context.Context, system *System, about subject) ([]*pluginv1.RequestRule, error) {
	if !system.SupportsRules {
		return nil, nil
	}
	all, err := s.rules.List(ctx, system.Owner, about.title.GetMediaType())
	if err != nil {
		return nil, err
	}
	undecided := func(rule rules.Rule) bool {
		return rule.Enabled && rule.Conditions.MatchesRequester(about.requester) && rule.Conditions.NeedsLookup()
	}
	if !about.complete && slices.ContainsFunc(all, undecided) {
		key := titleKey(about.title)
		if about.facts, err = s.access.TitleFacts(ctx, key.MediaType, key.TMDBID); err != nil {
			return nil, err
		}
	}
	return ruleMessages(rules.Matching(all, about.facts, about.requester))
}

// ruleMessages puts rules in the plugin's terms.
func ruleMessages(from []rules.Rule) ([]*pluginv1.RequestRule, error) {
	out := make([]*pluginv1.RequestRule, len(from))
	for i, rule := range from {
		values, err := structpb.NewStruct(rule.Values)
		if err != nil {
			return nil, fmt.Errorf("reading what request rule %s sets: %w", rule.ID, err)
		}
		out[i] = &pluginv1.RequestRule{Id: rule.ID, Name: rule.Name, Values: values}
	}
	return out, nil
}
